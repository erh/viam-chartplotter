// mapsync is a multi-purpose CLI for the chartplotter's OSM data
// pipeline. Today it has one subcommand:
//
//	mapsync ingest --pbf <path> --mongo <uri> --region <key>
//
// More subcommands (e.g. region inspection, tile prerender, mongo
// query helpers) can be added to the dispatch table in main().
//
// Usage examples:
//
//	mapsync ingest --pbf /tmp/NewYork.osm.pbf \
//	                --mongo mongodb://localhost:27017 \
//	                --region us-new-york
//
//	mapsync ingest --pbf /tmp/NewYork.osm.pbf \
//	                --mongo "mongodb+srv://user:pass@cluster.example.net/?retryWrites=true" \
//	                --db osm --coll features \
//	                --region us-new-york
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/erh/viam-chartplotter/mapdata/noaa"
	"github.com/erh/viam-chartplotter/mapdata/osmingest"
	"github.com/erh/viam-chartplotter/mapdata/osmtiler"
)

func main() {
	if len(os.Args) < 2 {
		topUsage()
		os.Exit(2)
	}
	sub, args := os.Args[1], os.Args[2:]
	switch sub {
	case "ingest":
		if err := runIngest(args); err != nil {
			fmt.Fprintf(os.Stderr, "ingest: %v\n", err)
			os.Exit(1)
		}
	case "query":
		if err := runQuery(args); err != nil {
			fmt.Fprintf(os.Stderr, "query: %v\n", err)
			os.Exit(1)
		}
	case "gentile":
		if err := runGenTile(args); err != nil {
			fmt.Fprintf(os.Stderr, "gentile: %v\n", err)
			os.Exit(1)
		}
	case "backfill-geomlow":
		if err := runBackfillGeomLow(args); err != nil {
			fmt.Fprintf(os.Stderr, "backfill-geomlow: %v\n", err)
			os.Exit(1)
		}
	case "backfill-lowzoom":
		if err := runBackfillLowZoom(args); err != nil {
			fmt.Fprintf(os.Stderr, "backfill-lowzoom: %v\n", err)
			os.Exit(1)
		}
	case "backfill-noaa-lowzoom":
		if err := runBackfillNoaaLowZoom(args); err != nil {
			fmt.Fprintf(os.Stderr, "backfill-noaa-lowzoom: %v\n", err)
			os.Exit(1)
		}
	case "help", "-h", "--help":
		topUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %q\n", sub)
		topUsage()
		os.Exit(2)
	}
}

func topUsage() {
	fmt.Fprintln(os.Stderr, "Usage: mapsync <subcommand> [flags]")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "Subcommands:")
	fmt.Fprintln(os.Stderr, "  OSM (osm_* collections):")
	fmt.Fprintln(os.Stderr, "    ingest        Read a .osm.pbf and upsert kept features into MongoDB")
	fmt.Fprintln(os.Stderr, "    query         Show + count the features a given tile would query for")
	fmt.Fprintln(os.Stderr, "    gentile       Render a tile PNG by querying the MongoDB collection")
	fmt.Fprintln(os.Stderr, "    backfill-geomlow  Add simplified geomLow to existing osm_overview/osm_coastal docs (no re-ingest)")
	fmt.Fprintln(os.Stderr, "    backfill-lowzoom  Build the curated osm_lowzoom collection (z7/z8 band) from existing docs")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "  NOAA (noaa collection):")
	fmt.Fprintln(os.Stderr, "    backfill-noaa-lowzoom  Build the curated noaa_lowzoom collection (z7..z10 band, valid-simplified geometry)")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "NOAA ENC ingest lives in the datasync binary (see `make ingest-noaa`).")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, `Run "mapsync <subcommand> --help" for subcommand flags.`)
}

// ----- ingest --------------------------------------------------------------

func runIngest(args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	pbfFlag := fs.String("pbf", "",
		"path to input .osm.pbf (kept for back-compat; you can also pass PBF paths as positional args)")
	mongoURI := fs.String("mongo", "", "MongoDB connection URI (required)")
	dbName := fs.String("db", "osm", "MongoDB database name")
	// --coll is gone — we now write to fixed per-bucket collection names
	// (osm_overview/coastal/detail/skip). The bucket split is the
	// whole point of this rev; one collection-name knob would mean either
	// per-bucket prefixes (operational noise) or breaking back-compat
	// silently (worse). Easier to make it explicit.
	region := fs.String("region", "",
		"region key recorded on every document (only valid with a single PBF; multi-file mode derives one region per file)")
	batchSize := fs.Int("batch", 1000, "bulk upsert batch size")
	procs := fs.Int("procs", 0,
		"PBF decoder workers per file (default: runtime.NumCPU() / workers, min 1)")
	workers := fs.Int("workers", 0,
		"concurrent PBF ingest workers when multiple PBFs are given (default min(2, len(paths)); tune up for larger boxes)")
	force := fs.Bool("force", false,
		"re-ingest even when an ingest-meta doc says this region's PBF hash already matches")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *mongoURI == "" {
		fs.Usage()
		return fmt.Errorf("--mongo is required")
	}

	// Collect PBF paths from --pbf (back-compat) plus positional args.
	// Positional usage: `mapsync ingest --mongo ... a.pbf b.pbf c.pbf`.
	var pbfPaths []string
	if *pbfFlag != "" {
		pbfPaths = append(pbfPaths, *pbfFlag)
	}
	pbfPaths = append(pbfPaths, fs.Args()...)
	if len(pbfPaths) == 0 {
		fs.Usage()
		return fmt.Errorf("no PBF paths given; pass with --pbf or as positional args")
	}
	if *region != "" && len(pbfPaths) > 1 {
		return fmt.Errorf("--region is only valid with a single PBF; with %d files each region is derived from the filename",
			len(pbfPaths))
	}

	if *workers <= 0 {
		*workers = 2
		if *workers > len(pbfPaths) {
			*workers = len(pbfPaths)
		}
	}
	if *procs <= 0 {
		// Default per-file decoder thread count. With N workers running
		// in parallel and the same NumCPU as before, we'd oversubscribe
		// massively; divide so total active threads ≈ NumCPU.
		*procs = runtime.NumCPU() / *workers
		if *procs < 1 {
			*procs = 1
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// One Mongo connection, shared across all worker goroutines. The
	// driver pool is goroutine-safe and lets us amortise the setup cost
	// (connect + osmingest.EnsureIndexes is non-trivial against a remote
	// Mongo). Workers each grab the same *mongo.Collection.
	connectCtx, connectCancel := context.WithTimeout(ctx, 15*time.Second)
	defer connectCancel()
	client, err := mongo.Connect(connectCtx, options.Client().ApplyURI(*mongoURI))
	if err != nil {
		return fmt.Errorf("mongo connect: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = client.Disconnect(dctx)
	}()
	if err := client.Ping(connectCtx, nil); err != nil {
		return fmt.Errorf("mongo ping: %w", err)
	}
	db := client.Database(*dbName)
	colls := osmtiler.OpenOSMCollections(db)
	fmt.Fprintf(os.Stderr, "connected to %s (%s/%s/%s/%s)\n",
		*dbName, osmtiler.CollOverview, osmtiler.CollCoastal, osmtiler.CollDetail, osmtiler.CollSkip)
	if err := osmingest.EnsureIndexes(ctx, colls); err != nil {
		return err
	}

	// Per-file ingest opts. Derive a region key from each filename
	// unless the caller explicitly supplied one (single-file only).
	jobs := make([]osmingest.Options, len(pbfPaths))
	multi := len(pbfPaths) > 1
	for i, p := range pbfPaths {
		jobOpts := osmingest.Options{
			PBFPath:   p,
			Region:    *region,
			BatchSize: *batchSize,
			Procs:     *procs,
			Force:     *force,
		}
		if jobOpts.Region == "" {
			jobOpts.Region = deriveRegionFromPBF(p)
		}
		if multi {
			jobOpts.Out = &prefixWriter{prefix: jobOpts.Region}
		}
		jobs[i] = jobOpts
	}

	fmt.Fprintf(os.Stderr, "ingesting %d PBF(s) with up to %d workers (%d decoder threads each)\n",
		len(jobs), *workers, *procs)

	// Worker pool: cap concurrency at *workers, surface the first
	// error so we don't keep churning on the rest, but let in-flight
	// workers drain rather than hard-cancel mid-batch (a hard cancel
	// would leave a partial ingest-meta record that could confuse a
	// later re-run).
	sem := make(chan struct{}, *workers)
	var wg sync.WaitGroup
	errs := make([]error, len(jobs))
	for i := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			errs[idx] = osmingest.Ingest(ctx, colls, jobs[idx])
		}(i)
	}
	wg.Wait()

	// Aggregate. Return the first failure; print the rest so the
	// operator can see them all in one go.
	var firstErr error
	for i, e := range errs {
		if e == nil {
			continue
		}
		fmt.Fprintf(os.Stderr, "[%s] FAILED: %v\n", jobs[i].Region, e)
		if firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", jobs[i].Region, e)
		}
	}
	return firstErr
}

// deriveRegionFromPBF turns "europe/germany-latest.osm.pbf" into
// "germany". Strips the directory, the ".osm.pbf"/".pbf" extension, and
// the Geofabrik convention "-latest" suffix.
func deriveRegionFromPBF(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, ".osm.pbf")
	base = strings.TrimSuffix(base, ".pbf")
	base = strings.TrimSuffix(base, "-latest")
	return base
}

// stderrLineMu serialises whole-line writes to os.Stderr across
// prefixWriters from different workers, so a long progress line from
// region A never interleaves with one from region B at the byte level.
// Each prefixWriter still has its own per-goroutine partial-line buffer.
var stderrLineMu sync.Mutex

// prefixWriter prepends "[<prefix>] " to every newline-terminated line
// written into it before forwarding to os.Stderr under stderrLineMu.
// Partial trailing lines are buffered until a newline arrives.
type prefixWriter struct {
	prefix string
	buf    []byte
}

func (pw *prefixWriter) Write(p []byte) (int, error) {
	pw.buf = append(pw.buf, p...)
	for {
		i := -1
		for j, b := range pw.buf {
			if b == '\n' {
				i = j
				break
			}
		}
		if i < 0 {
			break
		}
		line := pw.buf[:i+1]
		stderrLineMu.Lock()
		_, _ = os.Stderr.WriteString("[" + pw.prefix + "] ")
		_, _ = os.Stderr.Write(line)
		stderrLineMu.Unlock()
		pw.buf = pw.buf[i+1:]
	}
	return len(p), nil
}

// ----- shared flag set for query / gentile --------------------------------

// tileQueryOpts wraps osmtiler.QueryOptions with the Mongo connection
// flags both `query` and `gentile` need. Keeping the wrapper here
// (rather than in the library) lets the library stay flag-agnostic
// while these two subcommands share one place to register all the
// common knobs.
type tileQueryOpts struct {
	mongoURI string
	dbName   string
	osmtiler.QueryOptions
}

func addTileQueryFlags(fs *flag.FlagSet) *tileQueryOpts {
	o := &tileQueryOpts{}
	fs.StringVar(&o.mongoURI, "mongo", "", "MongoDB connection URI (required)")
	fs.StringVar(&o.dbName, "db", "osm", "MongoDB database name")
	fs.BoolVar(&o.IncludeMinZoom, "min-zoom", true,
		"include {minZoom: {$lte: z}} so only features visible at this zoom are returned")
	fs.IntVar(&o.ZoomOverride, "zoom", -1,
		"override the zoom used in the minZoom filter; default is the tile's own z")
	fs.StringVar(&o.Region, "region", "", "if set, restrict to docs whose region == this key")
	fs.StringVar(&o.Class, "class", "", "if set, restrict to docs whose class == this string")
	return o
}

// ----- query ---------------------------------------------------------------

func runQuery(args []string) error {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	opts := addTileQueryFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if opts.mongoURI == "" || len(rest) != 1 {
		fs.Usage()
		return fmt.Errorf("usage: query --mongo <uri> [flags] <z>/<x>/<y>")
	}
	z, x, y, err := parseTileCoord(rest[0])
	if err != nil {
		return err
	}

	q := opts.QueryOptions
	q.PadBuffer = false // plain counts use the tile's exact bbox
	filter := osmtiler.BuildTileFilter(z, x, y, q)
	minLon, minLat, maxLon, maxLat := osmtiler.TileBoundsLonLat(z, x, y)

	fmt.Printf("tile        z=%d x=%d y=%d\n", z, x, y)
	fmt.Printf("bbox        lon=[%.6f .. %.6f]  lat=[%.6f .. %.6f]\n",
		minLon, maxLon, minLat, maxLat)
	fmt.Println()

	pretty, err := json.MarshalIndent(filter, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println("filter (paste into mongosh, run against each bucket):")
	fmt.Printf("  db.%s.find(%s).count()\n", osmtiler.CollOverview, indentJSON(string(pretty), "  "))
	fmt.Printf("  db.%s.find(%s).count()\n", osmtiler.CollCoastal, indentJSON(string(pretty), "  "))
	fmt.Printf("  db.%s.find(%s).count()\n", osmtiler.CollDetail, indentJSON(string(pretty), "  "))
	fmt.Println()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(opts.mongoURI))
	if err != nil {
		return fmt.Errorf("mongo connect: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = client.Disconnect(dctx)
	}()
	if err := client.Ping(ctx, nil); err != nil {
		return fmt.Errorf("mongo ping: %w", err)
	}
	colls := osmtiler.OpenOSMCollections(client.Database(opts.dbName))

	// Count per bucket so the operator can see where the cost lands —
	// at low zoom most of the time should be in overview; coastal
	// dominates at z=8..11; detail at z=12+.
	var total int64
	var totalElapsed time.Duration
	for _, b := range []osmtiler.MinZoomBucket{
		osmtiler.BucketOverview, osmtiler.BucketCoastal, osmtiler.BucketDetail,
	} {
		start := time.Now()
		n, err := colls.For(b).CountDocuments(ctx, filter)
		elapsed := time.Since(start)
		if err != nil {
			return fmt.Errorf("count %s: %w", b.CollectionName(), err)
		}
		fmt.Printf("  %-20s %8d features in %s\n", b.CollectionName(), n, elapsed.Round(time.Millisecond))
		total += n
		totalElapsed += elapsed
	}
	fmt.Printf("count       %d features in %s (sum across buckets)\n", total, totalElapsed.Round(time.Millisecond))
	return nil
}

// ----- gentile -------------------------------------------------------------

func runGenTile(args []string) error {
	fs := flag.NewFlagSet("gentile", flag.ContinueOnError)
	opts := addTileQueryFlags(fs)
	out := fs.String("out", "",
		`output path; "" means tile-<z>-<x>-<y>.png, "-" writes to stdout`)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if opts.mongoURI == "" || len(rest) != 1 {
		fs.Usage()
		return fmt.Errorf("usage: gentile --mongo <uri> [flags] <z>/<x>/<y>")
	}
	z, x, y, err := parseTileCoord(rest[0])
	if err != nil {
		return err
	}
	if *out == "" {
		*out = fmt.Sprintf("tile-%d-%d-%d.png", z, x, y)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(opts.mongoURI))
	if err != nil {
		return fmt.Errorf("mongo connect: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = client.Disconnect(dctx)
	}()
	if err := client.Ping(ctx, nil); err != nil {
		return fmt.Errorf("mongo ping: %w", err)
	}
	colls := osmtiler.OpenOSMCollections(client.Database(opts.dbName))

	// Pad the bbox so the renderer has the cross-tile label-overdraw
	// features it expects (LabelBuffer pixels worth on each side).
	q := opts.QueryOptions
	q.PadBuffer = true
	queryStart := time.Now()
	features, stats, err := osmtiler.FetchTileFeaturesMulti(ctx, colls, z, x, y, q)
	if err != nil {
		return err
	}
	queryElapsed := time.Since(queryStart)

	renderStart := time.Now()
	png, err := osmtiler.RenderTileFromFeatures(features, z, x, y)
	if err != nil {
		return fmt.Errorf("render: %w", err)
	}
	renderElapsed := time.Since(renderStart)

	if *out == "-" {
		if _, err := os.Stdout.Write(png); err != nil {
			return err
		}
	} else {
		if err := os.WriteFile(*out, png, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", *out, err)
		}
	}

	fmt.Fprintf(os.Stderr, "tile z=%d x=%d y=%d\n", z, x, y)
	fmt.Fprintf(os.Stderr, "  query:    %d docs (%s of BSON, %d decode-skipped) in %s\n",
		stats.Docs, osmingest.HumanBytes(stats.BytesRead), stats.DecodeFail, queryElapsed.Round(time.Millisecond))
	fmt.Fprintf(os.Stderr, "  features: %d kept after decode\n", len(features))
	fmt.Fprintf(os.Stderr, "  render:   %s PNG in %s\n",
		osmingest.HumanBytes(int64(len(png))), renderElapsed.Round(time.Millisecond))
	if *out != "-" {
		fmt.Fprintf(os.Stderr, "  out:      %s\n", *out)
	}
	return nil
}

// parseTileCoord parses a "z/x/y" string into integer components.
func parseTileCoord(s string) (z, x, y int, err error) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("tile coord must be z/x/y, got %q", s)
	}
	zi, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, 0, fmt.Errorf("bad z: %w", err)
	}
	xi, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, 0, fmt.Errorf("bad x: %w", err)
	}
	yi, err := strconv.Atoi(parts[2])
	if err != nil {
		return 0, 0, 0, fmt.Errorf("bad y: %w", err)
	}
	return zi, xi, yi, nil
}

// indentJSON re-prefixes every line after the first with `prefix`
// so a multi-line JSON object lines up under the leading "db.x.find("
// when rendered as a single Printf.
func indentJSON(s, prefix string) string {
	return strings.ReplaceAll(s, "\n", "\n"+prefix)
}

// ----- backfill-lowzoom ----------------------------------------------------

// runBackfillLowZoom (re)builds the curated osm_lowzoom collection from the
// existing osm_overview / osm_coastal docs, without re-ingesting any PBF. It
// copies in only the features that QualifyForLowZoom (band classes; point
// labels or big enough to be visible at z8), storing the pre-simplified geomLow
// geometry so the z7/z8 query touches a small, fast collection instead of the
// 41M-doc overview bucket. Idempotent: upserts by _id, so re-runs refresh.
func runBackfillLowZoom(args []string) error {
	fs := flag.NewFlagSet("backfill-lowzoom", flag.ContinueOnError)
	mongoURI := fs.String("mongo", os.Getenv("MONGO_URI"), "MongoDB URI")
	dbName := fs.String("db", "osm", "MongoDB database")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if v := os.Getenv("MONGO_DB"); v != "" && !flagSet(fs, "db") {
		*dbName = v
	}
	if *mongoURI == "" {
		fs.Usage()
		return fmt.Errorf("--mongo (or $MONGO_URI) required")
	}

	ctx := context.Background()
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(connectCtx, options.Client().ApplyURI(*mongoURI))
	if err != nil {
		return fmt.Errorf("mongo connect: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = client.Disconnect(dctx)
	}()
	if err := client.Ping(connectCtx, nil); err != nil {
		return fmt.Errorf("mongo ping: %w", err)
	}
	db := client.Database(*dbName)
	low := db.Collection(osmtiler.CollLowZoom)

	// Merge into the (unindexed) collection first — building the 2dsphere index
	// per-insert during $merge is far slower than a single bulk index build at
	// the end. Start clean so the build can't trip over stale partial data.
	if err := low.Drop(ctx); err != nil {
		return fmt.Errorf("drop %s: %w", osmtiler.CollLowZoom, err)
	}
	for _, src := range []string{osmtiler.CollOverview, osmtiler.CollCoastal} {
		if err := backfillLowZoomFrom(ctx, db.Collection(src), src); err != nil {
			return fmt.Errorf("%s: %w", src, err)
		}
	}

	// 2dsphere render index so the z7/z8 $geoIntersects query is fast. Built once
	// over the finished collection (the copied geometry is the valid original).
	fmt.Printf("building %s index ...\n", osmtiler.CollLowZoom)
	if _, err := low.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "geometry", Value: "2dsphere"},
			{Key: "minZoom", Value: 1},
			{Key: "class", Value: 1},
		},
		Options: options.Index().SetName("geo_minZoom_class"),
	}); err != nil {
		return fmt.Errorf("lowzoom index: %w", err)
	}
	fmt.Printf("%s ready: %d docs\n", osmtiler.CollLowZoom, func() int64 {
		n, _ := low.EstimatedDocumentCount(ctx)
		return n
	}())
	return nil
}

// backfillLowZoomFrom copies the qualifying docs from one source bucket into
// osm_lowzoom using a server-side aggregation $merge — no 51M-doc round-trip to
// the client. The $match replicates osmtiler.QualifiesForLowZoom (band class;
// point, or bbox longer side >= lowZoomMinSpanDeg); docs are copied VERBATIM
// (valid original geometry stays indexed, geomLow kept for the render's
// UseLowGeom path). whenMatched=replace makes re-runs idempotent.
func backfillLowZoomFrom(ctx context.Context, src *mongo.Collection, name string) error {
	band := bson.A{"natural", "landuse", "leisure", "road", "railway", "aeroway", "admin", "place"}
	span := bson.M{"$max": bson.A{
		bson.M{"$subtract": bson.A{
			bson.M{"$arrayElemAt": bson.A{"$bbox", 2}},
			bson.M{"$arrayElemAt": bson.A{"$bbox", 0}},
		}},
		bson.M{"$subtract": bson.A{
			bson.M{"$arrayElemAt": bson.A{"$bbox", 3}},
			bson.M{"$arrayElemAt": bson.A{"$bbox", 1}},
		}},
	}}
	match := bson.M{
		"class": bson.M{"$in": band},
		"$or": bson.A{
			bson.M{"kind": "point"},
			bson.M{"$expr": bson.M{"$gte": bson.A{span, osmtiler.LowZoomMinSpanDeg}}},
		},
	}
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: match}},
		bson.D{{Key: "$merge", Value: bson.M{
			"into":           osmtiler.CollLowZoom,
			"on":             "_id",
			"whenMatched":    "replace",
			"whenNotMatched": "insert",
		}}},
	}
	start := time.Now()
	fmt.Printf("  %-16s merging qualifying docs into %s ...\n", name, osmtiler.CollLowZoom)
	cur, err := src.Aggregate(ctx, pipeline, options.Aggregate().SetAllowDiskUse(true))
	if err != nil {
		return fmt.Errorf("aggregate $merge: %w", err)
	}
	// $merge yields no documents; just drain + close.
	_ = cur.All(ctx, &[]bson.M{})
	fmt.Printf("%-16s done in %s\n", name, time.Since(start).Round(time.Second))
	return nil
}

// ----- backfill-noaa-lowzoom -----------------------------------------------

// noaaLowZoomBatch is how many docs we bulk-insert per round when building
// noaa_lowzoom. Big enough to amortise round-trips, small enough to bound memory
// (we hold each batch's source docs to re-insert any per-doc 2dsphere rejects).
const noaaLowZoomBatch = 2000

// runBackfillNoaaLowZoom (re)builds the curated noaa_lowzoom collection from the
// existing noaa documents — no ENC re-ingest. Membership is the overview band:
// usage band <= noaa.LowZoomMaxBand AND (renders by noaa.LowZoomMaxZoom, or is a
// coarse depth contour). Each kept doc is stored with its geometry SWAPPED to the
// pre-simplified geomLow (when present) so the collection's 2dsphere index is
// small and the z7..z10 $geoIntersects is fast.
//
// The catch: a Douglas–Peucker-simplified ring can self-intersect (and stray
// degenerate source geometries collapse to <2 points), which the 2dsphere index
// rejects. So we build the index on the EMPTY collection first and insert
// unordered: Mongo validates each doc and rejects the bad ones individually,
// and we re-insert exactly those with their ORIGINAL (valid) geometry. The
// original always indexes — it's what the main `noaa` 2dsphere holds. Result:
// 100% coverage, mostly-simplified, always-valid. Idempotent: drops + rebuilds.
func runBackfillNoaaLowZoom(args []string) error {
	fs := flag.NewFlagSet("backfill-noaa-lowzoom", flag.ContinueOnError)
	mongoURI := fs.String("mongo", os.Getenv("MONGO_URI"), "MongoDB URI")
	dbName := fs.String("db", "osm", "MongoDB database")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if v := os.Getenv("MONGO_DB"); v != "" && !flagSet(fs, "db") {
		*dbName = v
	}
	if *mongoURI == "" {
		fs.Usage()
		return fmt.Errorf("--mongo (or $MONGO_URI) required")
	}

	ctx := context.Background()
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(connectCtx, options.Client().ApplyURI(*mongoURI))
	if err != nil {
		return fmt.Errorf("mongo connect: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = client.Disconnect(dctx)
	}()
	if err := client.Ping(connectCtx, nil); err != nil {
		return fmt.Errorf("mongo ping: %w", err)
	}
	db := client.Database(*dbName)
	src := db.Collection(noaa.CollNOAA)
	low := db.Collection(noaa.CollLowZoom)

	// Start clean, then build the index on the EMPTY collection so every insert
	// is 2dsphere-validated (that's what surfaces the per-doc rejects).
	if err := low.Drop(ctx); err != nil {
		return fmt.Errorf("drop %s: %w", noaa.CollLowZoom, err)
	}
	if err := noaa.EnsureLowZoomIndex(ctx, low); err != nil {
		return err
	}

	// Overview-band membership — mirrors render's queryTileFeatures gating so the
	// curated set is exactly what z7..z10 paints: coarse bands, plus the coarse
	// depth contours that surface regardless of their stored minZoom.
	match := bson.M{
		"usageBand": bson.M{"$lte": noaa.LowZoomMaxBand},
		"$or": bson.A{
			bson.M{"minZoom": bson.M{"$lte": noaa.LowZoomMaxZoom}},
			bson.M{"objectClass": "DEPCNT"},
		},
	}
	cur, err := src.Find(ctx, match)
	if err != nil {
		return fmt.Errorf("find source: %w", err)
	}
	defer cur.Close(ctx)

	start := time.Now()
	var batch []bson.M
	var inserted, simplifiedRejects, unfixable int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		ins, rej, bad, err := noaaLowZoomFlush(ctx, low, batch)
		inserted += ins
		simplifiedRejects += rej
		unfixable += bad
		batch = batch[:0]
		return err
	}
	fmt.Printf("building %s from %s ...\n", noaa.CollLowZoom, noaa.CollNOAA)
	for cur.Next(ctx) {
		var d bson.M
		if err := cur.Decode(&d); err != nil {
			continue
		}
		batch = append(batch, d)
		if len(batch) >= noaaLowZoomBatch {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("source cursor: %w", err)
	}
	if err := flush(); err != nil {
		return err
	}

	n, _ := low.EstimatedDocumentCount(ctx)
	fmt.Printf("%s ready: %d docs in %s (simplified-geometry rejects fell back to full: %d; unfixable dropped: %d)\n",
		noaa.CollLowZoom, n, time.Since(start).Round(time.Second), simplifiedRejects, unfixable)
	if unfixable > 0 {
		fmt.Printf("  note: %d docs failed 2dsphere validation even at full resolution and were skipped\n", unfixable)
	}
	return nil
}

// noaaLowZoomFlush inserts one batch into noaa_lowzoom with geometry swapped to
// the simplified geomLow, unordered so the 2dsphere validator rejects bad docs
// individually. Those rejects are re-inserted with their ORIGINAL geometry (the
// one the main `noaa` index already holds). Returns (inserted, simplifiedRejects,
// stillBad). A doc that fails even at full resolution is dropped (counted in
// stillBad) rather than aborting the build.
func noaaLowZoomFlush(ctx context.Context, low *mongo.Collection, batch []bson.M) (int64, int64, int64, error) {
	models := make([]mongo.WriteModel, 0, len(batch))
	for _, d := range batch {
		models = append(models, mongo.NewInsertOneModel().SetDocument(noaaLowZoomDoc(d, true)))
	}
	res, err := low.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	var inserted int64
	if res != nil {
		inserted = res.InsertedCount
	}
	bwe, ok := err.(mongo.BulkWriteException)
	if err != nil && !ok {
		return inserted, 0, 0, fmt.Errorf("bulk insert: %w", err)
	}
	if !ok || len(bwe.WriteErrors) == 0 {
		return inserted, 0, 0, nil
	}

	// Pass 2: re-insert the simplified-geometry rejects using full geometry.
	fix := make([]mongo.WriteModel, 0, len(bwe.WriteErrors))
	for _, we := range bwe.WriteErrors {
		fix = append(fix, mongo.NewInsertOneModel().SetDocument(noaaLowZoomDoc(batch[we.Index], false)))
	}
	res2, err2 := low.BulkWrite(ctx, fix, options.BulkWrite().SetOrdered(false))
	if res2 != nil {
		inserted += res2.InsertedCount
	}
	var stillBad int64
	if bwe2, ok := err2.(mongo.BulkWriteException); ok {
		stillBad = int64(len(bwe2.WriteErrors))
	} else if err2 != nil {
		return inserted, int64(len(bwe.WriteErrors)), 0, fmt.Errorf("bulk insert (fallback): %w", err2)
	}
	return inserted, int64(len(bwe.WriteErrors)) - stillBad, stillBad, nil
}

// noaaLowZoomDoc copies a source noaa doc for insertion into noaa_lowzoom. When
// useLow is true and the doc carries a geomLow, geometry is swapped to it (the
// simplified one); otherwise geometry is left as the original. The geomLow field
// itself is dropped — the stored geometry already IS the version we draw.
func noaaLowZoomDoc(src bson.M, useLow bool) bson.M {
	out := make(bson.M, len(src))
	for k, v := range src {
		if k == "geomLow" {
			continue
		}
		out[k] = v
	}
	if useLow {
		if gl, ok := src["geomLow"]; ok && gl != nil {
			out["geometry"] = gl
		}
	}
	return out
}

// ----- backfill-geomlow ----------------------------------------------------

// runBackfillGeomLow adds the pre-simplified geomLow geometry to existing
// osm_overview / osm_coastal documents (the buckets the z7..z11 land-cover band
// queries), without re-downloading or re-ingesting any PBF. It reads each
// line/polygon doc, Douglas–Peucker-simplifies the geometry at
// osmtiler.LowGeomTolerance, and $sets geomLow when simplification actually
// drops vertices. Idempotent: docs that already have geomLow are skipped, and
// docs that don't reduce are simply left as-is (the query path falls back to
// their full geometry).
func runBackfillGeomLow(args []string) error {
	fs := flag.NewFlagSet("backfill-geomlow", flag.ContinueOnError)
	mongoURI := fs.String("mongo", os.Getenv("MONGO_URI"), "MongoDB URI")
	dbName := fs.String("db", "osm", "MongoDB database")
	batchSize := fs.Int("batch", 2000, "bulk-update batch size")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if v := os.Getenv("MONGO_DB"); v != "" && !flagSet(fs, "db") {
		*dbName = v
	}
	if *mongoURI == "" {
		fs.Usage()
		return fmt.Errorf("--mongo (or $MONGO_URI) required")
	}

	ctx := context.Background()
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(connectCtx, options.Client().ApplyURI(*mongoURI))
	if err != nil {
		return fmt.Errorf("mongo connect: %w", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = client.Disconnect(dctx)
	}()
	if err := client.Ping(connectCtx, nil); err != nil {
		return fmt.Errorf("mongo ping: %w", err)
	}
	colls := osmtiler.OpenOSMCollections(client.Database(*dbName))

	// Only the overview + coastal buckets are queried at the overview band
	// (z7..z11); the detail bucket (z12+) always renders full geometry.
	for _, b := range []osmtiler.MinZoomBucket{osmtiler.BucketOverview, osmtiler.BucketCoastal} {
		coll := colls.For(b)
		if err := backfillGeomLowColl(ctx, coll, b.CollectionName(), *batchSize); err != nil {
			return fmt.Errorf("%s: %w", b.CollectionName(), err)
		}
	}
	return nil
}

// flagSet reports whether a flag was explicitly set on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func backfillGeomLowColl(ctx context.Context, coll *mongo.Collection, name string, batchSize int) error {
	// Only line/polygon features can simplify, and only those missing geomLow
	// need processing — so re-runs after a partial pass are cheap.
	filter := bson.M{
		"kind":    bson.M{"$in": bson.A{"line", "polygon"}},
		"geomLow": bson.M{"$exists": false},
	}
	// Pull just what we need to rebuild geomLow: id, kind, and geometry.
	proj := bson.M{"_id": 1, "kind": 1, "geometry": 1}
	cur, err := coll.Find(ctx, filter, options.Find().SetProjection(proj).SetNoCursorTimeout(true))
	if err != nil {
		return fmt.Errorf("find: %w", err)
	}
	defer cur.Close(ctx)

	var scanned, updated int64
	var models []mongo.WriteModel
	flush := func() error {
		if len(models) == 0 {
			return nil
		}
		res, err := coll.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
		if err != nil {
			return fmt.Errorf("bulk write: %w", err)
		}
		updated += res.ModifiedCount
		models = models[:0]
		return nil
	}

	start := time.Now()
	for cur.Next(ctx) {
		scanned++
		feat, derr := osmtiler.DecodeFeature(cur.Current)
		if derr != nil {
			continue // skip undecodable docs; the renderer skips them too
		}
		var idDoc struct {
			ID string `bson:"_id"`
		}
		if err := bson.Unmarshal(cur.Current, &idDoc); err != nil || idDoc.ID == "" {
			continue
		}
		kindStr := "line"
		if feat.Kind == osmtiler.GeomPolygon {
			kindStr = "polygon"
		}
		gl := osmingest.LowGeomFor(kindStr, feat.Coords)
		if gl == nil {
			continue // simplification wouldn't reduce — leave it to full-geom fallback
		}
		models = append(models, mongo.NewUpdateOneModel().
			SetFilter(bson.M{"_id": idDoc.ID}).
			SetUpdate(bson.M{"$set": bson.M{"geomLow": gl}}))
		if len(models) >= batchSize {
			if err := flush(); err != nil {
				return err
			}
			fmt.Printf("  %-16s scanned=%d updated=%d (%s)\n", name, scanned, updated, time.Since(start).Round(time.Second))
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("cursor: %w", err)
	}
	if err := flush(); err != nil {
		return err
	}
	fmt.Printf("%-16s done: scanned=%d updated=%d in %s\n", name, scanned, updated, time.Since(start).Round(time.Second))
	return nil
}
