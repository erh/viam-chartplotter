// Package osmingest loads OpenStreetMap extracts (.osm.pbf) into the osm_*
// collections the renderer and search read. `mapsync ingest` runs it over files
// on disk; datasync runs it over the regions in its config, downloading them
// from Geofabrik first (see SyncRegions).
package osmingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/paulmach/osm"
	"github.com/paulmach/osm/osmpbf"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/erh/viam-chartplotter/mapdata/osmtiler"
)

// Options says what one Ingest call loads and how.
type Options struct {
	PBFPath string
	// Region is recorded on every document and prefixes its _id, so loading
	// the same region again updates it in place. It can't contain a colon.
	Region    string
	BatchSize int // bulk upsert batch size; 0 = 1000
	Procs     int // PBF decoder workers; 0 = one per CPU
	// Force loads the file even when the region's recorded hash matches it.
	Force bool
	// Prune removes the region's features that the file no longer has. Leave it
	// off for a file that covers only part of the region.
	Prune bool
	// Out receives progress lines; nil means os.Stderr.
	Out io.Writer
}

func (o Options) writer() io.Writer {
	if o.Out != nil {
		return o.Out
	}
	return os.Stderr
}

// featureDoc is the BSON shape we write to MongoDB. _id is a stable
// composite of (region, OSM type, OSM id [, ring index]) so a second
// ingest of a refreshed PBF upserts in place rather than duplicating.
//
// The Geometry field is GeoJSON-shaped so callers can drop a 2dsphere
// index on it and use $geoIntersects to query features for a tile bbox
// without rebuilding any of this in application code.
type featureDoc struct {
	ID           string      `bson:"_id"`
	Region       string      `bson:"region"`
	OSMType      string      `bson:"osmType"`
	OSMID        int64       `bson:"osmID"`
	RingIndex    int         `bson:"ringIndex,omitempty"`
	Class        string      `bson:"class"`
	Kind         string      `bson:"kind"`
	Name         string      `bson:"name,omitempty"`
	Ref          string      `bson:"ref,omitempty"`
	RoadKind     string      `bson:"roadKind,omitempty"`
	MinZoom      int         `bson:"minZoom"`
	MinLabelZoom int         `bson:"minLabelZoom"`
	BBox         [4]float64  `bson:"bbox"` // [minLon, minLat, maxLon, maxLat]
	Geometry     interface{} `bson:"geometry"`
	// GeomLow is the geometry pre-simplified (Douglas–Peucker) to ~1px at
	// osmtiler.LowGeomMaxZoom, set only for line/polygon features whose
	// simplification actually drops vertices. The overview-band query path
	// coalesces it into "geometry" so z7..z11 land-cover renders don't choke on
	// full-resolution forest polygons. nil (omitted) → query falls back to
	// the full Geometry.
	GeomLow interface{} `bson:"geomLow,omitempty"`
	// Run is when the ingest that last saw this feature started (Unix seconds).
	// Prune removes what the latest run didn't see, and when regions overlap the
	// renderer draws the copy with the highest Run. Absent on documents written
	// before this field existed.
	Run  int64             `bson:"run,omitempty"`
	Tags map[string]string `bson:"tags,omitempty"`
}

// LowGeomFor returns the simplified low-zoom geometry for a line/polygon's
// coords, or nil when simplification wouldn't help (point geometry, or no
// vertices dropped, or the result would degenerate below a valid line/ring).
func LowGeomFor(kind string, coords []osmtiler.LonLat) interface{} {
	if kind != "line" && kind != "polygon" {
		return nil
	}
	low, reduced := osmtiler.SimplifyLonLat(coords, osmtiler.LowGeomTolerance)
	if !reduced {
		return nil
	}
	minPts := 2
	if kind == "polygon" {
		minPts = 4
	}
	if len(low) < minPts {
		return nil
	}
	return geometryForRing(kind, low)
}

// Ingest processes a single PBF into the four bucket collections.
// Caller owns the Mongo connection and is responsible for having
// already run EnsureIndexes — both are one-shot
// setup that's shared across all PBFs in a parallel multi-file ingest.
func Ingest(ctx context.Context, colls *osmtiler.OSMCollections, opts Options) error {
	out := opts.writer()
	if opts.Region == "" || strings.Contains(opts.Region, ":") {
		return fmt.Errorf("bad region name %q", opts.Region)
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 1000
	}
	if opts.Procs <= 0 {
		opts.Procs = runtime.NumCPU()
	}
	run := time.Now().Unix()

	// Hash the PBF and check ingest-meta — if a previous ingest
	// of this region recorded the same hash and the collections
	// still have roughly the expected number of feature docs,
	// there's nothing new to write. Saves ~minutes per re-run.
	hashStart := time.Now()
	pbfHash, pbfSize, err := hashFile(opts.PBFPath)
	if err != nil {
		return fmt.Errorf("hash pbf: %w", err)
	}
	fmt.Fprintf(out, "pbf hash: sha256:%s… (%s, %s)\n",
		pbfHash[:12], HumanBytes(pbfSize), time.Since(hashStart).Round(time.Millisecond))

	if !opts.Force {
		if skip, why := shouldSkipIngest(ctx, colls, opts.Region, pbfHash); skip {
			fmt.Fprintf(out, "skip: %s\n", why)
			_, err := colls.Overview.UpdateOne(ctx, bson.M{"_id": ingestMetaID(opts.Region)},
				bson.M{"$set": bson.M{"checkedAt": time.Now()}})
			return err
		} else if why != "" {
			fmt.Fprintf(out, "re-ingest: %s\n", why)
		}
	}

	// Pass 1 — relations only. Identify the multipolygons we'll
	// later emit, plus the way IDs they reference so we know to
	// keep their geometry in pass 2.
	relPass, memberWays, err := scanRelations(ctx, opts.PBFPath, opts.Procs)
	if err != nil {
		return fmt.Errorf("relations pass: %w", err)
	}
	fmt.Fprintf(out, "pass 1: %d multipolygon relations, %d member way ids\n",
		len(relPass), len(memberWays))

	// Pass 2 — nodes + ways. Emit node POIs / way features directly;
	// stash coords for relation members. After pass 2 we stitch and
	// emit the multipolygon features.
	w := newBucketRouter(colls, opts.BatchSize, run, out)
	memberCoords, err := scanNodesAndWays(ctx, opts, memberWays, w)
	if err != nil {
		return fmt.Errorf("nodes/ways pass: %w", err)
	}
	fmt.Fprintf(out, "pass 2: emitted %d node/way features, kept %d member way geometries\n",
		w.emitted(), len(memberCoords))

	if err := emitRelations(ctx, opts, relPass, memberCoords, w); err != nil {
		return fmt.Errorf("emit relations: %w", err)
	}
	fmt.Fprintf(out, "emitted %d total features\n", w.emitted())

	if err := w.flush(ctx); err != nil {
		return fmt.Errorf("final flush: %w", err)
	}
	if be := w.bulkErrors(); be > 0 {
		fmt.Fprintf(out, "done: %d upserts (%d batches, %d docs rejected by server)\n",
			w.upserted(), w.batches(), be)
	} else {
		fmt.Fprintf(out, "done: %d upserts (%d batches)\n", w.upserted(), w.batches())
	}

	if opts.Prune {
		if err := pruneRegion(ctx, colls, opts.Region, run, int64(w.emitted()), out); err != nil {
			return fmt.Errorf("prune: %w", err)
		}
	}

	// Persist the ingest-meta so a future run on the same PBF can
	// short-circuit. Count the actual region docs across all four
	// bucket collections (BulkWrite Ordered=false can have left a few
	// behind in any bucket) so the skip-tolerance check has a true
	// baseline. The meta doc itself lives in the overview collection
	// (any single one would do — overview is just the convention).
	actualCount, err := countRegionDocs(ctx, colls, opts.Region)
	if err != nil {
		return fmt.Errorf("post-count: %w", err)
	}
	if err := writeIngestMeta(ctx, colls.Overview, opts.Region, pbfHash, pbfSize, actualCount); err != nil {
		return fmt.Errorf("write ingest meta: %w", err)
	}
	fmt.Fprintf(out, "ingest-meta: region=%s hash=%s… docs=%d\n",
		opts.Region, pbfHash[:12], actualCount)
	return nil
}

// pruneRegion deletes the region's documents that run didn't write: features
// gone from OSM, and old copies in another collection of ones that moved there.
// It refuses when the run wrote much less than the region already held, which is
// more likely a bad extract than a shrinking country.
func pruneRegion(ctx context.Context, colls *osmtiler.OSMCollections, region string, run, emitted int64, out io.Writer) error {
	have, err := countRegionDocs(ctx, colls, region)
	if err != nil {
		return err
	}
	if !safeToPrune(emitted, have) {
		fmt.Fprintf(out, "warn: extract has %d features but %s holds %d; not removing any\n", emitted, region, have)
		return nil
	}
	var total int64
	for _, c := range []*mongo.Collection{colls.Overview, colls.Coastal, colls.Detail, colls.Skip, colls.LowZoom} {
		res, err := c.DeleteMany(ctx, bson.M{
			"region": region,
			"run":    bson.M{"$ne": run},
			"_id":    bson.M{"$ne": ingestMetaID(region)},
		})
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name(), err)
		}
		// The low-zoom collection holds copies, so it isn't counted.
		if c != colls.LowZoom {
			total += res.DeletedCount
		}
	}
	fmt.Fprintf(out, "pruned %d features no longer in %s\n", total, region)
	return nil
}

// safeToPrune reports whether a run that emitted this many features may delete
// the rest of a region holding have documents, which include the run's own.
func safeToPrune(emitted, have int64) bool {
	return emitted > 0 && emitted*10 >= have*7
}

// countRegionDocs sums the per-bucket doc counts for the given region.
func countRegionDocs(ctx context.Context, colls *osmtiler.OSMCollections, region string) (int64, error) {
	var total int64
	for _, b := range []osmtiler.MinZoomBucket{
		osmtiler.BucketOverview, osmtiler.BucketCoastal, osmtiler.BucketDetail, osmtiler.BucketSkip,
	} {
		n, err := colls.For(b).CountDocuments(ctx, bson.M{"region": region})
		if err != nil {
			return 0, fmt.Errorf("%s: %w", b.CollectionName(), err)
		}
		total += n
	}
	return total, nil
}

// ----- ingest-meta helpers -------------------------------------------------

// ingestMetaID returns the _id we use for the per-region meta doc.
// Lives in the same collection as the features so we don't have to
// configure / index a second collection; the `_ingest_meta:` prefix
// guarantees no collision with feature documents (whose ids look
// like "<region>:<osmType>:<osmID>[:<ring>]").
func ingestMetaID(region string) string { return "_ingest_meta:" + region }

// shouldSkipIngest returns (true, why) when the recorded meta says
// this PBF has already been fully ingested and the bucket collections
// still hold ~the expected number of region docs. Returns (false, why)
// when we recognize the region but think it needs re-ingest, with
// `why` describing the reason. (false, "") means no prior meta.
//
// The meta lives in the overview collection by convention (any single
// one would do); the doc count is summed across all four buckets.
func shouldSkipIngest(ctx context.Context, colls *osmtiler.OSMCollections, region, pbfHash string) (bool, string) {
	var meta struct {
		PBFHash  string `bson:"pbfHash"`
		DocCount int64  `bson:"docCount"`
	}
	err := colls.Overview.FindOne(ctx, bson.M{"_id": ingestMetaID(region)}).Decode(&meta)
	if err != nil {
		return false, ""
	}
	if meta.PBFHash != pbfHash {
		return false, fmt.Sprintf("PBF hash changed (was %s… now %s…)",
			truncHash(meta.PBFHash), truncHash(pbfHash))
	}
	actual, err := countRegionDocs(ctx, colls, region)
	if err != nil {
		return false, fmt.Sprintf("count docs: %v", err)
	}
	// Tolerate up to 5% missing (manual cleanup, partial bulk-write
	// rejects, etc.). Below that we re-ingest to refill.
	minOK := meta.DocCount * 95 / 100
	if actual < minOK {
		return false, fmt.Sprintf("doc count too low (have %d, expected ~%d, recorded %d)",
			actual, minOK, meta.DocCount)
	}
	return true, fmt.Sprintf("already ingested: hash sha256:%s… matches, %d docs across buckets (recorded %d)",
		truncHash(pbfHash), actual, meta.DocCount)
}

// writeIngestMeta upserts the meta document for one region.
func writeIngestMeta(ctx context.Context, coll *mongo.Collection, region, pbfHash string, pbfSize, docCount int64) error {
	doc := bson.M{
		"_id":        ingestMetaID(region),
		"region":     region,
		"pbfHash":    pbfHash,
		"pbfSize":    pbfSize,
		"docCount":   docCount,
		"ingestedAt": time.Now(),
	}
	_, err := coll.UpdateOne(ctx,
		bson.M{"_id": doc["_id"]},
		bson.M{"$set": doc},
		options.Update().SetUpsert(true))
	return err
}

// hashFile streams a SHA-256 over the file at path and returns the
// hex digest plus the number of bytes read. Used to detect "is this
// PBF byte-identical to the one we ingested before?"
func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func truncHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// ----- PBF walk ------------------------------------------------------------

type relDesc struct {
	ID        osm.RelationID
	Class     osmtiler.Class
	Name      string
	Tags      osm.Tags
	OuterWays []osm.WayID
}

func scanRelations(ctx context.Context, pbfPath string, procs int) ([]relDesc, map[osm.WayID]struct{}, error) {
	f, err := os.Open(pbfPath)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	sc := osmpbf.New(ctx, f, procs)
	sc.SkipNodes = true
	sc.SkipWays = true
	sc.FilterRelation = func(r *osm.Relation) bool {
		// Keep every multipolygon AND every boundary relation. We used to
		// gate on the class classifier here, which is what made adding a new
		// render rule a re-ingest event — every refinement we've ever done
		// needed the relation pass re-run. Storing all of these is the
		// "ingest cleanly, no filtering" rule from OSM_TILES_PLAN.md;
		// classification happens at render time from the stored tag map.
		//
		// boundary relations matter for admin lines: a state/county border's
		// geometry lives in the relation (type=boundary), and its member ways
		// are usually untagged or carry only a lower (county) admin_level — so
		// borders defined relation-only, like the NY state line inland, never
		// got ingested. They're stored as ClassAdmin polygons (boundary=
		// administrative → ClassAdmin); the renderer strokes the ring as the
		// border line (no fill).
		t := r.Tags.Find("type")
		return t == "multipolygon" || t == "boundary"
	}
	defer sc.Close()

	var out []relDesc
	members := map[osm.WayID]struct{}{}
	for sc.Scan() {
		r, ok := sc.Object().(*osm.Relation)
		if !ok {
			continue
		}
		rd := relDesc{
			ID:    r.ID,
			Class: osmtiler.Classify(r.Tags),
			Name:  r.Tags.Find("name"),
			Tags:  r.Tags,
		}
		for _, m := range r.Members {
			if m.Type != osm.TypeWay {
				continue
			}
			if m.Role != "outer" && m.Role != "" {
				continue
			}
			wid := osm.WayID(m.Ref)
			rd.OuterWays = append(rd.OuterWays, wid)
			members[wid] = struct{}{}
		}
		if len(rd.OuterWays) > 0 {
			out = append(out, rd)
		}
	}
	return out, members, sc.Err()
}

// scanNodesAndWays drives pass 2 of the ingest. To bound memory on
// state-sized PBFs we split it into three sub-passes through the file,
// each filtering down to a single element type:
//
//  1. ways → collect the set of node IDs the kept-ways actually
//     reference (`neededNodes`). Without this filter we'd be forced to
//     buffer every node coord in the PBF (most are unused); for
//     California that's a ~3 GB map per worker. Pre-filtering trims
//     it to roughly the half that's actually referenced.
//  2. nodes → store only `neededNodes` coords in a packed `nodeStore`,
//     and emit POI docs for tagged nodes as we go. Untagged nodes that
//     aren't in `neededNodes` are simply dropped on the floor.
//  3. ways again → with the now-populated nodeStore, build per-way
//     coord slices and emit way docs + relation `memberCoords`.
//
// The extra two PBF reads cost wall-clock (~30s per pass on a 1 GB
// extract from local disk), but pay for themselves many times over in
// reduced RAM peak — which matters more for parallel ingest, where
// peak × workers is the figure that fits in physical memory.
//
// `memberWays` is the set of way IDs the relations pass flagged as
// outer-ring members; we keep those + every tagged way.
func scanNodesAndWays(ctx context.Context, opts Options, memberWays map[osm.WayID]struct{}, w *bucketRouter) (map[osm.WayID][]osmtiler.LonLat, error) {
	out := opts.writer()

	// Predicate shared by passes 1 and 3: do we want this way's
	// geometry? Both passes need exactly the same set so the per-way
	// node IDs we collected match the per-way coords we'll resolve.
	keepWay := func(wy *osm.Way) bool {
		if _, ok := memberWays[wy.ID]; ok {
			return true
		}
		return len(wy.Tags) > 0
	}

	info, statErr := os.Stat(opts.PBFPath)
	if statErr == nil {
		fmt.Fprintf(out, "pass 2: scanning %.1f MB of PBF (3 sub-passes for memory budget)\n",
			float64(info.Size())/(1<<20))
	}

	// --- pass 2a: walk ways, collect needed node IDs --------------
	neededNodes := map[osm.NodeID]struct{}{}
	if err := withWaysOnlyScanner(ctx, opts, keepWay, func(wy *osm.Way) error {
		for _, n := range wy.Nodes {
			neededNodes[n.ID] = struct{}{}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("pass 2a (way node ids): %w", err)
	}
	fmt.Fprintf(out, "pass 2a: %d distinct nodes referenced by kept ways\n", len(neededNodes))

	// --- pass 2b: walk nodes, store the ones we need + emit POIs --
	nodes := newNodeStore()
	nodes.hint(len(neededNodes))
	if err := withNodesOnlyScanner(ctx, opts, func(n *osm.Node) bool {
		// Keep the node if it's referenced by a kept way OR carries
		// tags (every tagged node becomes a POI doc). Either way the
		// decoder hands it back to us; we decide what to do with it
		// in the body below.
		if _, need := neededNodes[n.ID]; need {
			return true
		}
		return len(n.Tags) > 0
	}, func(n *osm.Node) error {
		if _, need := neededNodes[n.ID]; need {
			nodes.Set(n.ID, n.Lon, n.Lat)
		}
		if len(n.Tags) == 0 {
			return nil
		}
		doc := nodeDoc(opts.Region, n, osmtiler.Classify(n.Tags))
		return w.upsert(ctx, doc)
	}); err != nil {
		return nil, fmt.Errorf("pass 2b (node store): %w", err)
	}
	fmt.Fprintf(out, "pass 2b: stored %d node coords\n", nodes.Len())

	// Drop the needed-set now that nodeStore is populated — saves
	// ~16 bytes per node ID before we go into pass 2c.
	neededNodes = nil

	// --- pass 2c: walk ways again, emit docs and memberCoords ------
	memberCoords := map[osm.WayID][]osmtiler.LonLat{}
	if err := withWaysOnlyScanner(ctx, opts, keepWay, func(e *osm.Way) error {
		coords := make([]osmtiler.LonLat, 0, len(e.Nodes))
		for _, n := range e.Nodes {
			p, ok := nodes.Get(n.ID)
			if !ok {
				continue
			}
			coords = append(coords, p)
		}
		if _, want := memberWays[e.ID]; want && len(coords) >= 2 {
			memberCoords[e.ID] = coords
		}
		if len(e.Tags) == 0 || len(coords) < 2 {
			return nil
		}
		doc := wayDoc(opts.Region, e, osmtiler.Classify(e.Tags), coords)
		return w.upsert(ctx, doc)
	}); err != nil {
		return nil, fmt.Errorf("pass 2c (way docs): %w", err)
	}

	return memberCoords, nil
}

// withWaysOnlyScanner opens the PBF, runs `cb` for each way the filter
// admits, and tears the scanner down on the way out. Nodes and
// relations blobs are skipped at the protobuf level so the decoder
// doesn't pay the deserialization cost (the bytes still get read off
// disk, but that's bounded by I/O).
func withWaysOnlyScanner(ctx context.Context, opts Options, filter func(*osm.Way) bool, cb func(*osm.Way) error) error {
	f, err := os.Open(opts.PBFPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := osmpbf.New(ctx, f, opts.Procs)
	sc.SkipNodes = true
	sc.SkipRelations = true
	sc.FilterWay = filter
	defer sc.Close()
	for sc.Scan() {
		wy, ok := sc.Object().(*osm.Way)
		if !ok {
			continue
		}
		if err := cb(wy); err != nil {
			return err
		}
	}
	return sc.Err()
}

// withNodesOnlyScanner does the equivalent for nodes — only blobs
// containing nodes are decoded; ways and relations are skipped.
func withNodesOnlyScanner(ctx context.Context, opts Options, filter func(*osm.Node) bool, cb func(*osm.Node) error) error {
	f, err := os.Open(opts.PBFPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := osmpbf.New(ctx, f, opts.Procs)
	sc.SkipWays = true
	sc.SkipRelations = true
	sc.FilterNode = filter
	defer sc.Close()
	for sc.Scan() {
		n, ok := sc.Object().(*osm.Node)
		if !ok {
			continue
		}
		if err := cb(n); err != nil {
			return err
		}
	}
	return sc.Err()
}

func emitRelations(ctx context.Context, opts Options, rels []relDesc, memberCoords map[osm.WayID][]osmtiler.LonLat, w *bucketRouter) error {
	skippedHuge := 0
	for _, rd := range rels {
		// Admin boundaries are stored as per-member-way LINES, not assembled
		// rings. A state/country outline assembled into one closed ring blows
		// past maxRingVertices and gets dropped (that's why the NY/US state
		// lines were missing); and it needn't close (it spans extracts). Each
		// member way is small and renders the same — the renderer strokes each.
		if rd.Class == osmtiler.ClassAdmin {
			idx := 0
			for _, wid := range rd.OuterWays {
				coords := memberCoords[wid]
				if len(coords) < 2 {
					continue
				}
				if err := w.upsert(ctx, relRingDoc(opts.Region, rd, idx, coords)); err != nil {
					return err
				}
				idx++
			}
			continue
		}
		rings := osmtiler.AssembleOuterRings(rd.OuterWays, memberCoords)
		for i, ring := range rings {
			if len(ring) > maxRingVertices {
				// Greenland / Nunavut / Antarctica coastline rings can
				// run to millions of vertices, exceeding MongoDB's 16 MB
				// BSON doc limit and getting the whole batch rejected
				// client-side. Drop the ring with a log line — the rest
				// of the relation's rings (and every other relation in
				// this PBF) should still ingest cleanly.
				//
				// Long-term fix would be Douglas-Peucker simplification
				// at the per-zoom level we render at, but for a chart
				// underlay even a missing Greenland is fine — the chart
				// itself draws the coastline.
				skippedHuge++
				fmt.Fprintf(opts.writer(),
					"  warn: skipping relation %d ring %d (%q): %d vertices > %d limit\n",
					rd.ID, i, rd.Name, len(ring), maxRingVertices)
				continue
			}
			doc := relRingDoc(opts.Region, rd, i, ring)
			if err := w.upsert(ctx, doc); err != nil {
				return err
			}
		}
	}
	if skippedHuge > 0 {
		fmt.Fprintf(opts.writer(), "skipped %d rings over %d vertices\n", skippedHuge, maxRingVertices)
	}
	return nil
}

// maxRingVertices is the per-ring vertex cap we use to keep an
// assembled multipolygon below MongoDB's 16 MB BSON doc limit. At
// ~24 bytes per [lon,lat] pair (2 doubles + BSON array overhead),
// 500_000 vertices serialise to roughly 12 MB — comfortably under
// 16 MB once the doc's metadata (tags, region, class, …) is added.
const maxRingVertices = 500_000

// ----- doc builders --------------------------------------------------------

func nodeDoc(region string, n *osm.Node, class osmtiler.Class) featureDoc {
	return featureDoc{
		ID:           fmt.Sprintf("%s:node:%d", region, n.ID),
		Region:       region,
		OSMType:      "node",
		OSMID:        int64(n.ID),
		Class:        class.String(),
		Kind:         "point",
		Name:         n.Tags.Find("name"),
		Ref:          n.Tags.Find("ref"),
		MinZoom:      int(osmtiler.GeomMinZoom(class, n.Tags)),
		MinLabelZoom: int(osmtiler.LabelMinZoom(class, n.Tags)),
		BBox:         [4]float64{n.Lon, n.Lat, n.Lon, n.Lat},
		Geometry: bson.M{
			"type":        "Point",
			"coordinates": []float64{n.Lon, n.Lat},
		},
		Tags: tagsAsMap(n.Tags),
	}
}

func wayDoc(region string, w *osm.Way, class osmtiler.Class, coords []osmtiler.LonLat) featureDoc {
	closed := len(coords) >= 4 && coords[0] == coords[len(coords)-1]
	kind := "line"
	if closed && isAreaClass(class) {
		kind = "polygon"
	}
	doc := featureDoc{
		ID:           fmt.Sprintf("%s:way:%d", region, w.ID),
		Region:       region,
		OSMType:      "way",
		OSMID:        int64(w.ID),
		Class:        class.String(),
		Kind:         kind,
		Name:         w.Tags.Find("name"),
		Ref:          w.Tags.Find("ref"),
		MinZoom:      int(osmtiler.GeomMinZoom(class, w.Tags)),
		MinLabelZoom: int(osmtiler.LabelMinZoom(class, w.Tags)),
		BBox:         bboxOf(coords),
	}
	if class == osmtiler.ClassRoad {
		doc.RoadKind = roadKindName(osmtiler.RoadKindFor(w.Tags.Find("highway")))
	}
	doc.Geometry = geometryForRing(kind, coords)
	doc.GeomLow = LowGeomFor(kind, coords)
	doc.Tags = tagsAsMap(w.Tags)
	return doc
}

// tagsAsMap copies the osm.Tags slice into a plain map[string]string for
// BSON storage. Returns nil for an empty input so the BSON ",omitempty"
// tag elides the field on disk for tagless features (only happens for
// relation rings that pick up tags from their parent relation).
func tagsAsMap(tags osm.Tags) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		m[t.Key] = t.Value
	}
	return m
}

// geometryForRing builds a 2dsphere-acceptable GeoJSON object from
// coords. For polygons we clean the ring (drop consecutive duplicates,
// ensure closure) and verify simplicity. OSM has many self-touching
// "polygons" — buildings with pinch points, parks tagged as a single
// closed way that figure-eights — which MongoDB rejects with
// "Loop is not valid: ... Duplicate vertices: a and b". When that
// happens we downgrade to a LineString: still spatially queryable
// via $geoIntersects, still draws as an outline, just no fill.
func geometryForRing(kind string, coords []osmtiler.LonLat) bson.M {
	if kind == "polygon" {
		if cleaned, ok := cleanSimpleRing(coords); ok {
			return bson.M{
				"type":        "Polygon",
				"coordinates": []any{lonLatRing(cleaned)},
			}
		}
		// Fall through: downgrade to LineString for the index. The
		// doc's `kind` stays "polygon" so a downstream renderer can
		// still treat it as an area if it has its own simpler check.
	}
	return bson.M{
		"type":        "LineString",
		"coordinates": lonLatRing(coords),
	}
}

// cleanSimpleRing removes consecutive duplicate vertices, ensures the
// ring closes (first vertex == last), and returns ok=false if the
// resulting ring still has any non-adjacent duplicate vertex (the
// MongoDB "Duplicate vertices" failure mode).
func cleanSimpleRing(coords []osmtiler.LonLat) ([]osmtiler.LonLat, bool) {
	if len(coords) < 3 {
		return nil, false
	}
	out := make([]osmtiler.LonLat, 0, len(coords))
	out = append(out, coords[0])
	for i := 1; i < len(coords); i++ {
		if coords[i] != coords[i-1] {
			out = append(out, coords[i])
		}
	}
	if len(out) < 3 {
		return nil, false
	}
	if out[0] != out[len(out)-1] {
		out = append(out, out[0])
	}
	if len(out) < 4 {
		return nil, false
	}
	seen := make(map[osmtiler.LonLat]struct{}, len(out)-1)
	for i := 0; i < len(out)-1; i++ {
		if _, dup := seen[out[i]]; dup {
			return out, false
		}
		seen[out[i]] = struct{}{}
	}
	return out, true
}

func relRingDoc(region string, rd relDesc, ringIdx int, coords []osmtiler.LonLat) featureDoc {
	// Admin boundaries are stored as LINES, not area polygons. As a polygon a
	// state/county outline $geoIntersects every interior tile (the tile lies
	// inside the area), so every tile in the state would fetch and stroke the
	// whole outline — huge waste. As a line it only matches tiles the border
	// actually crosses, and the renderer strokes ClassAdmin lines as the border.
	kind := "polygon"
	if rd.Class == osmtiler.ClassAdmin {
		kind = "line"
	}
	return featureDoc{
		ID:           fmt.Sprintf("%s:rel:%d:%d", region, rd.ID, ringIdx),
		Region:       region,
		OSMType:      "rel",
		OSMID:        int64(rd.ID),
		RingIndex:    ringIdx,
		Class:        rd.Class.String(),
		Kind:         kind,
		Name:         rd.Name,
		MinZoom:      int(osmtiler.GeomMinZoom(rd.Class, rd.Tags)),
		MinLabelZoom: int(osmtiler.LabelMinZoom(rd.Class, rd.Tags)),
		BBox:         bboxOf(coords),
		Geometry:     geometryForRing(kind, coords),
		GeomLow:      LowGeomFor(kind, coords),
		Tags:         tagsAsMap(rd.Tags),
	}
}

// EnsureIndexes creates the indexes every osm_* collection needs for rendering
// and for loading. Call it once before Ingest. Idempotent.
func EnsureIndexes(ctx context.Context, colls *osmtiler.OSMCollections) error {
	for _, b := range []osmtiler.MinZoomBucket{
		osmtiler.BucketOverview, osmtiler.BucketCoastal, osmtiler.BucketDetail, osmtiler.BucketSkip,
	} {
		if err := ensureFeatureIndexes(ctx, colls.For(b), b); err != nil {
			return fmt.Errorf("ensure indexes %s: %w", b.CollectionName(), err)
		}
	}
	// The curated low-zoom collection (z7/z8 band) is queried like a bucket.
	if err := ensureFeatureIndexes(ctx, colls.LowZoom, osmtiler.BucketOverview); err != nil {
		return fmt.Errorf("ensure indexes %s: %w", osmtiler.CollLowZoom, err)
	}
	return nil
}

// ensureFeatureIndexes creates the indexes the tile-render query path
// expects for a single bucket collection. Called once per bucket at the
// start of every ingest run so fresh collections come up correctly
// without a separate mongo-shell step. Idempotent when the spec matches
// an existing same-named index (no rebuild); spec mismatch returns
// IndexOptionsConflict so the operator can decide. If you change the
// spec on a populated collection, drop the old index by hand once
// (`db.features_<bucket>.dropIndex("geo_minZoom_class")`) and re-run.
//
// The skip bucket gets only the region index — it holds minZoom=255
// docs the renderer never $geoIntersects-queries, so the 2dsphere
// index would be pure overhead.
func ensureFeatureIndexes(ctx context.Context, coll *mongo.Collection, bucket osmtiler.MinZoomBucket) error {
	models := []mongo.IndexModel{
		{
			// Admin/inspection queries that don't pin geography
			// (e.g. "all docs in this region", border-dedup work,
			// post-ingest region count).
			Keys:    bson.D{{Key: "region", Value: 1}},
			Options: options.Index().SetName("region_1"),
		},
	}
	if bucket != osmtiler.BucketSkip {
		// Primary render query: $geoIntersects on a tile bbox, optionally
		// filtered by minZoom (range) and class. The compound key serves
		// bbox-only, bbox+minZoom, and the full bbox+minZoom+class via
		// index-prefix matching. No partial filter needed — the bucket
		// split already restricts this collection to a known minZoom
		// range, so every doc here is queryable.
		models = append(models, mongo.IndexModel{
			Keys: bson.D{
				{Key: "geometry", Value: "2dsphere"},
				{Key: "minZoom", Value: 1},
				{Key: "class", Value: 1},
			},
			Options: options.Index().SetName("geo_minZoom_class"),
		})
	}
	_, err := coll.Indexes().CreateMany(ctx, models)
	return err
}

// ----- bulk upsert ---------------------------------------------------------

type upserter struct {
	coll      *mongo.Collection
	batchSize int
	out       io.Writer
	pending   []mongo.WriteModel
	emitted   int
	upserted  int
	batches   int

	// Per-doc-failure tracking. With Ordered=false BulkWrite, the
	// 2dsphere validator can reject individual docs without us
	// losing the rest of the batch — we count them and log a sample
	// instead of aborting.
	bulkErrors   int
	loggedSample bool
}

func newUpserter(coll *mongo.Collection, batchSize int, out io.Writer) *upserter {
	if out == nil {
		out = os.Stderr
	}
	return &upserter{coll: coll, batchSize: batchSize, out: out}
}

func (u *upserter) upsert(ctx context.Context, doc featureDoc) error {
	u.pending = append(u.pending,
		mongo.NewUpdateOneModel().
			SetFilter(bson.M{"_id": doc.ID}).
			SetUpdate(bson.M{"$set": doc}).
			SetUpsert(true),
	)
	u.emitted++
	if len(u.pending) >= u.batchSize {
		return u.flush(ctx)
	}
	// Periodic progress is the bucketRouter's job in the bucket-split
	// world — one aggregate "N emitted" line beats four uncoordinated
	// per-collection lines.
	return nil
}

func (u *upserter) flush(ctx context.Context) error {
	if len(u.pending) == 0 {
		return nil
	}
	res, err := u.coll.BulkWrite(ctx, u.pending,
		options.BulkWrite().SetOrdered(false))
	// With Ordered=false, BulkWrite returns a BulkWriteException on
	// per-op failures but still applies the rest of the batch. We
	// log a sample of the per-doc errors and treat the batch as
	// "partial success" instead of aborting — OSM has plenty of
	// quirky geometry that the 2dsphere validator rejects (self-
	// touching polygons, etc.), and losing those particular docs
	// shouldn't take down the whole ingest.
	if err != nil {
		var bwe mongo.BulkWriteException
		if errors.As(err, &bwe) {
			u.bulkErrors += len(bwe.WriteErrors)
			if !u.loggedSample && len(bwe.WriteErrors) > 0 {
				we := bwe.WriteErrors[0]
				fmt.Fprintf(u.out, "  warn: %d docs rejected by server in batch; sample [code=%d]: %s\n",
					len(bwe.WriteErrors), we.Code, we.Message)
				u.loggedSample = true
			}
		} else {
			return err
		}
	}
	if res != nil {
		u.upserted += int(res.UpsertedCount) + int(res.ModifiedCount) + int(res.MatchedCount)
	}
	u.batches++
	u.pending = u.pending[:0]
	return nil
}

// ----- bucket router -------------------------------------------------------

// bucketRouter holds one upserter per minZoom-bucket collection and
// routes each upserted doc to the right one based on its minZoom. The
// public interface (upsert / flush) mirrors *upserter so the scan
// functions don't care which one they have. Aggregate counters
// (emitted / upserted / batches / bulkErrors) sum across all four
// buckets; the periodic progress line lives here, not on the inner
// upserters, so the operator sees one cohesive log stream instead of
// four interleaved ones.
type bucketRouter struct {
	overview, coastal, detail, skip *upserter
	// lowzoom is the curated z7/z8 collection — a CROSS-CUTTING copy, not a
	// minZoom bucket: qualifying band features are written here (with simplified
	// geometry) IN ADDITION to their normal bucket. Kept out of all() so the
	// emitted/upserted counters don't double-count the copies.
	lowzoom *upserter
	run     int64 // stamped on every document
	out     io.Writer

	lastLog time.Time
}

func newBucketRouter(colls *osmtiler.OSMCollections, batchSize int, run int64, out io.Writer) *bucketRouter {
	if out == nil {
		out = os.Stderr
	}
	return &bucketRouter{
		overview: newUpserter(colls.Overview, batchSize, out),
		coastal:  newUpserter(colls.Coastal, batchSize, out),
		detail:   newUpserter(colls.Detail, batchSize, out),
		skip:     newUpserter(colls.Skip, batchSize, out),
		lowzoom:  newUpserter(colls.LowZoom, batchSize, out),
		run:      run,
		out:      out,
	}
}

// upsertersInBucketOrder enumerates the four upserters in the same
// order as the bucket enum so iteration is deterministic.
func (r *bucketRouter) all() []*upserter {
	return []*upserter{r.overview, r.coastal, r.detail, r.skip}
}

// pickUpserter routes a doc by its pre-computed minZoom field.
func (r *bucketRouter) pickUpserter(doc featureDoc) *upserter {
	switch osmtiler.BucketForMinZoom(uint8(doc.MinZoom)) {
	case osmtiler.BucketOverview:
		return r.overview
	case osmtiler.BucketCoastal:
		return r.coastal
	case osmtiler.BucketDetail:
		return r.detail
	default:
		return r.skip
	}
}

func (r *bucketRouter) upsert(ctx context.Context, doc featureDoc) error {
	doc.Run = r.run
	u := r.pickUpserter(doc)
	if err := u.upsert(ctx, doc); err != nil {
		return err
	}
	// Also copy qualifying band features into the curated low-zoom collection,
	// with the pre-simplified geometry, so the z7/z8 query stays tiny+fast.
	if lz, ok := lowZoomVariant(doc); ok {
		if err := r.lowzoom.upsert(ctx, lz); err != nil {
			return err
		}
	}
	if time.Since(r.lastLog) > 5*time.Second {
		msg := fmt.Sprintf("  ... %d emitted (%d upserted) [overview=%d coastal=%d detail=%d skip=%d]",
			r.emitted(), r.upserted(),
			r.overview.emitted, r.coastal.emitted, r.detail.emitted, r.skip.emitted)
		fmt.Fprintln(r.out, msg)
		r.lastLog = time.Now()
	}
	return nil
}

func (r *bucketRouter) flush(ctx context.Context) error {
	for _, u := range r.all() {
		if err := u.flush(ctx); err != nil {
			return err
		}
	}
	return r.lowzoom.flush(ctx)
}

// lowZoomVariant returns the curated-collection copy of a doc when it qualifies
// for the z7/z8 band (band class; point label or big enough to be visible),
// substituting the pre-simplified geomLow geometry. ok=false → don't copy it.
func lowZoomVariant(doc featureDoc) (featureDoc, bool) {
	span := doc.BBox[2] - doc.BBox[0]
	if sy := doc.BBox[3] - doc.BBox[1]; sy > span {
		span = sy
	}
	if !osmtiler.QualifiesForLowZoom(osmtiler.ClassFromString(doc.Class), doc.Kind == "point", span) {
		return featureDoc{}, false
	}
	// Copy verbatim: the indexed geometry stays the valid original; the render
	// path uses geomLow via UseLowGeom (a DP-simplified ring can self-intersect,
	// which a 2dsphere index would reject, so geomLow must not be the indexed
	// geometry).
	return doc, true
}

func (r *bucketRouter) emitted() int {
	n := 0
	for _, u := range r.all() {
		n += u.emitted
	}
	return n
}

func (r *bucketRouter) upserted() int {
	n := 0
	for _, u := range r.all() {
		n += u.upserted
	}
	return n
}

func (r *bucketRouter) batches() int {
	n := 0
	for _, u := range r.all() {
		n += u.batches
	}
	return n
}

func (r *bucketRouter) bulkErrors() int {
	n := 0
	for _, u := range r.all() {
		n += u.bulkErrors
	}
	return n
}

// ----- nodeStore -----------------------------------------------------------

// nodeStore is the per-PBF in-memory cache of node coords used during
// pass 2 to resolve way geometry. The naive `map[osm.NodeID]LonLat`
// implementation costs ~32 bytes per entry (8-byte key + 16-byte LonLat
// + ~8 bytes of bucket overhead at typical Go-map load); for a
// California-sized PBF (~100M nodes) that's ~3.2 GB per worker.
//
// nodeStore packs each coord pair into a single uint64 by quantising
// lon/lat to int32 micro-degrees (0.1 m precision at the equator), so
// the value half drops 16→8 bytes. Same key, smaller value → ~22 bytes
// per entry (~30% saving). Combined with the 3-pass scan that drops
// unreferenced nodes entirely, peak memory falls to roughly a third of
// the original map.
type nodeStore struct {
	m map[osm.NodeID]uint64
}

func newNodeStore() *nodeStore {
	return &nodeStore{m: map[osm.NodeID]uint64{}}
}

// hint pre-sizes the map. Use the count returned by the needed-node-IDs
// scan so the map doesn't grow-and-realloc its way up to final size,
// which is by far the costliest part of building a 100M-entry map.
func (s *nodeStore) hint(n int) {
	if n > len(s.m) {
		s.m = make(map[osm.NodeID]uint64, n)
	}
}

func (s *nodeStore) Set(id osm.NodeID, lon, lat float64) {
	s.m[id] = packLonLat(lon, lat)
}

func (s *nodeStore) Get(id osm.NodeID) (osmtiler.LonLat, bool) {
	p, ok := s.m[id]
	if !ok {
		return osmtiler.LonLat{}, false
	}
	return unpackLonLat(p), true
}

func (s *nodeStore) Len() int { return len(s.m) }

// packLonLat folds two float64 lon/lat values into one uint64 by
// rounding each to int32 micro-degrees. Lon ∈ [-180, 180] × 1e7 fits
// comfortably in int32 (range ±2.1e9), and 1e-7° ≈ 11 mm at the equator
// — far below the precision OSM contributors edit at.
func packLonLat(lon, lat float64) uint64 {
	li := int32(math.Round(lon * 1e7))
	la := int32(math.Round(lat * 1e7))
	return uint64(uint32(li))<<32 | uint64(uint32(la))
}

func unpackLonLat(p uint64) osmtiler.LonLat {
	li := int32(p >> 32)
	la := int32(p)
	return osmtiler.LonLat{
		Lon: float64(li) / 1e7,
		Lat: float64(la) / 1e7,
	}
}

// ----- helpers -------------------------------------------------------------

func bboxOf(coords []osmtiler.LonLat) [4]float64 {
	if len(coords) == 0 {
		return [4]float64{}
	}
	minLon, maxLon := coords[0].Lon, coords[0].Lon
	minLat, maxLat := coords[0].Lat, coords[0].Lat
	for _, c := range coords[1:] {
		switch {
		case c.Lon < minLon:
			minLon = c.Lon
		case c.Lon > maxLon:
			maxLon = c.Lon
		}
		switch {
		case c.Lat < minLat:
			minLat = c.Lat
		case c.Lat > maxLat:
			maxLat = c.Lat
		}
	}
	return [4]float64{minLon, minLat, maxLon, maxLat}
}

func lonLatRing(coords []osmtiler.LonLat) [][]float64 {
	out := make([][]float64, len(coords))
	for i, c := range coords {
		out[i] = []float64{c.Lon, c.Lat}
	}
	return out
}

func isAreaClass(c osmtiler.Class) bool {
	switch c {
	case osmtiler.ClassBuilding, osmtiler.ClassLanduse, osmtiler.ClassLeisure, osmtiler.ClassNatural, osmtiler.ClassWater:
		return true
	}
	return false
}

// HumanBytes formats a byte count with a single-character unit
// suffix (B, KiB, MiB, …) — used for the tile transfer log lines so
// "47 MB" is more readable than "49283147".
func HumanBytes(n int64) string {
	const (
		KiB = 1024
		MiB = 1024 * KiB
		GiB = 1024 * MiB
	)
	switch {
	case n >= GiB:
		return fmt.Sprintf("%.2f GiB", float64(n)/float64(GiB))
	case n >= MiB:
		return fmt.Sprintf("%.2f MiB", float64(n)/float64(MiB))
	case n >= KiB:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(KiB))
	}
	return fmt.Sprintf("%d B", n)
}

func roadKindName(k osmtiler.RoadKind) string {
	switch k {
	case osmtiler.RoadMotorway:
		return "motorway"
	case osmtiler.RoadTrunk:
		return "trunk"
	case osmtiler.RoadPrimary:
		return "primary"
	case osmtiler.RoadSecondary:
		return "secondary"
	case osmtiler.RoadTertiary:
		return "tertiary"
	case osmtiler.RoadResidential:
		return "residential"
	case osmtiler.RoadService:
		return "service"
	case osmtiler.RoadPath:
		return "path"
	}
	return ""
}
