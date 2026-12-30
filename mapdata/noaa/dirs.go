package noaa

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// LocalCellPrefix marks cells that came from a chart directory (IngestDirs)
// rather than from NOAA. It is part of the cell name, and so of every _id, which
// is what guarantees a local file can never overwrite a NOAA document.
const LocalCellPrefix = "local:"

// localUnknownScale is the compilation scale given to a local cell that doesn't
// state one. Consumers rank detail by scale and read 0 as the finest there is,
// so an unlabelled chart has to be treated as the coarsest instead.
const localUnknownScale = 100_000_000

// IsLocalCell reports whether a stored cell name came from a chart directory.
func IsLocalCell(cell string) bool { return strings.HasPrefix(cell, LocalCellPrefix) }

// unsupportedChartExts are chart formats people are likely to drop in a chart
// directory that this pipeline can't read. They are reported, not ignored.
var unsupportedChartExts = map[string]bool{
	".kap": true, ".bsb": true, ".mbtiles": true, ".oesenc": true,
	".oesu": true, ".senc": true, ".cm93": true, ".geotiff": true, ".gpkg": true,
}

// DirStats summarises one IngestDirs pass.
type DirStats struct {
	IngestStats
	Unchanged   int      // files already loaded, same bytes on disk
	NOAAWins    int      // files skipped because NOAA publishes that cell itself
	Duplicates  int      // files skipped because an earlier directory has that cell
	Unsupported []string // chart files in a format this can't read
	Errors      []string // directories and files that failed
}

// IngestDirs loads the S-57 cells (.000 plus any .001+ updates beside them) and
// MapMedia vector charts (.dbv) found under dirs into the noaa collection, stored under LocalCellPrefix.
//
// NOAA takes precedence: a cell NOAA itself publishes is not loaded, and any
// earlier local copy of it is removed. Everything else sits beside the NOAA data
// with its own compilation scale, and the renderer and auto-router let the more
// detailed chart win. When two directories hold the same cell, the one listed
// first is used. A cell whose files haven't changed is skipped. Cells whose
// files have disappeared are kept: an unmounted disk must not blank the chart.
//
// low is the curated overview collection, updated in step so local charts also
// show at z <= LowZoomMaxZoom; pass nil when it isn't built. One bad file or
// directory is recorded in Errors and doesn't stop the rest; the returned error
// is only for conditions that end the pass.
func IngestDirs(ctx context.Context, coll, low *mongo.Collection, dirs []string, logf func(string, ...any)) (DirStats, error) {
	var stats DirStats
	if coll == nil {
		return stats, fmt.Errorf("noaa: nil collection")
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	fail := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		stats.Errors = append(stats.Errors, msg)
		logf("chart dirs: %s", msg)
	}

	seen := map[string]string{} // cell -> path it was taken from
	for _, dir := range dirs {
		cells, unsupported, err := findChartFiles(dir)
		if err != nil {
			fail("%s: %v", dir, err)
		}
		for _, p := range unsupported {
			logf("chart dirs: %s is not a supported chart (.000 or .dbv) and can't be loaded", p)
		}
		stats.Unsupported = append(stats.Unsupported, unsupported...)
		if err == nil && len(cells) == 0 {
			logf("chart dirs: no .000 or .dbv charts under %s", dir)
		}

		for _, path := range cells {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			name := strings.ToUpper(CellNameFromPath(path))
			ingest, tiled := ingestLocalCell, strings.EqualFold(filepath.Ext(path), ".dbv")
			if tiled {
				ingest = ingestLocalDBV
			}
			if first, dup := seen[name]; dup {
				if first != path {
					stats.Duplicates++
					logf("chart dirs: skipping %s, already using %s", path, first)
				}
				continue
			}
			seen[name] = path

			_, published, err := LookupMeta(ctx, coll, name)
			if err != nil {
				return stats, fmt.Errorf("look up %s: %w", name, err)
			}
			if published && !tiled {
				stats.NOAAWins++
				if err := removeCell(ctx, coll, low, LocalCellPrefix+name); err != nil {
					return stats, err
				}
				continue
			}

			cs, unchanged, err := ingest(ctx, coll, low, name, path)
			if err != nil {
				if ctx.Err() != nil {
					return stats, ctx.Err()
				}
				fail("%s: %v", path, err)
				continue
			}
			if unchanged {
				stats.Unchanged++
				continue
			}
			stats.Cells += cs.Cells
			stats.Docs += cs.Docs
			stats.WriteErrors += cs.WriteErrors
			stats.GeomSkipped += cs.GeomSkipped
			stats.Pruned += cs.Pruned
			logf("chart dirs: %s: %d features (%d geom-skipped, %d write-errs, %d pruned)",
				path, cs.Docs, cs.GeomSkipped, cs.WriteErrors, cs.Pruned)
		}
	}
	return stats, nil
}

// findChartFiles walks dir for charts this can load, and separately lists chart files
// in formats this can't read. Results are sorted, so passes are repeatable. An
// unreadable subdirectory is reported in err without hiding what was found.
func findChartFiles(dir string) (cells, unsupported []string, err error) {
	// WalkDir doesn't descend into a root that is itself a symlink.
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("not a directory")
	}
	var firstErr error
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		switch ext := strings.ToLower(filepath.Ext(d.Name())); {
		case ext == ".000", ext == ".dbv":
			cells = append(cells, path)
		case unsupportedChartExts[ext]:
			unsupported = append(unsupported, path)
		}
		return nil
	})
	if firstErr == nil {
		firstErr = walkErr
	}
	sort.Strings(cells)
	sort.Strings(unsupported)
	return cells, unsupported, firstErr
}

// fileFingerprint identifies the current content of a cell — the base file and
// its numbered updates — by name, size and modification time. The parser version
// is included so a parser fix reloads local cells too.
func fileFingerprint(path string) (string, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	base := CellNameFromPath(path)
	h := sha256.New()
	fmt.Fprintf(h, "v%d\n", ParserVersion)
	for _, e := range entries { // ReadDir sorts by name
		ext := filepath.Ext(e.Name())
		if e.IsDir() || (!isUpdateExt(ext) && e.Name() != filepath.Base(path)) || strings.TrimSuffix(e.Name(), ext) != base {
			continue
		}
		info, err := os.Stat(filepath.Join(filepath.Dir(path), e.Name()))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s %d %d\n", e.Name(), info.Size(), info.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// isUpdateExt matches ".000", ".001", ….
func isUpdateExt(ext string) bool {
	if len(ext) != 4 {
		return false
	}
	for _, c := range ext[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func ingestLocalCell(ctx context.Context, coll, low *mongo.Collection, name, path string) (IngestStats, bool, error) {
	cell := LocalCellPrefix + name
	fingerprint, err := fileFingerprint(path)
	if err != nil {
		return IngestStats{}, false, err
	}
	meta, ok, err := LookupMeta(ctx, coll, cell)
	if err != nil {
		return IngestStats{}, false, err
	}
	if ok && meta.Fingerprint == fingerprint {
		return IngestStats{}, true, nil
	}

	res, err := ParseCell(cell, path)
	if err != nil {
		return IngestStats{}, false, err
	}
	if len(res.Docs) == 0 {
		return IngestStats{}, false, fmt.Errorf("no usable features")
	}
	for i := range res.Docs {
		if res.Docs[i].Scale <= 0 {
			res.Docs[i].Scale = localUnknownScale
		}
	}
	res.Meta.Fingerprint = fingerprint

	// The overview copy goes first: the metadata that marks this cell done is
	// written by storeCell, so a failure here is retried on the next pass.
	if low != nil {
		if err := upsertLowZoom(ctx, low, cell, res.Docs); err != nil {
			return IngestStats{}, false, err
		}
	}
	stats, err := storeCell(ctx, coll, res)
	return stats, false, err
}

// upsertLowZoom mirrors a cell's overview features into the curated low-zoom
// collection, with the same membership and geometry rules as the
// `mapsync backfill-noaa-lowzoom` that builds it.
func upsertLowZoom(ctx context.Context, low *mongo.Collection, cell string, docs []FeatureDoc) error {
	full := lowZoomDocs(docs)
	if err := upsertLowZoomDocs(ctx, low, cell, full); err != nil {
		return err
	}
	_, err := PruneCellDocs(ctx, low, cell, full)
	return err
}

// lowZoomDocs returns the docs that belong in the low-zoom collection.
func lowZoomDocs(docs []FeatureDoc) []FeatureDoc {
	var out []FeatureDoc
	for _, d := range docs {
		if d.UsageBand <= LowZoomMaxBand && (d.MinZoom <= LowZoomMaxZoom || d.ObjectClass == "DEPCNT") {
			out = append(out, d)
		}
	}
	return out
}

func upsertLowZoomDocs(ctx context.Context, low *mongo.Collection, cell string, docs []FeatureDoc) error {
	var full, thin []FeatureDoc
	for _, d := range lowZoomDocs(docs) {
		t := d
		if d.GeomLow != nil {
			t.Geometry = d.GeomLow
		}
		d.GeomLow, t.GeomLow = nil, nil
		full, thin = append(full, d), append(thin, t)
	}
	_, writeErrs, err := UpsertDocs(ctx, low, thin, 0)
	if err != nil {
		return err
	}
	if writeErrs > 0 && !IsTiledCell(cell) { // tiled charts have no simplified copy
		// Simplifying can make a valid polygon self-intersect. Those are stored
		// at full resolution instead.
		rejected, err := missingDocs(ctx, low, cell, full)
		if err != nil {
			return err
		}
		if _, _, err := UpsertDocs(ctx, low, rejected, 0); err != nil {
			return err
		}
	}
	return nil
}

// missingDocs returns the docs of a cell that aren't in the collection.
func missingDocs(ctx context.Context, coll *mongo.Collection, cell string, docs []FeatureDoc) ([]FeatureDoc, error) {
	cur, err := coll.Find(ctx, bson.M{"cell": cell}, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	have := map[string]bool{}
	for cur.Next(ctx) {
		var d struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		have[d.ID] = true
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	var out []FeatureDoc
	for _, d := range docs {
		if !have[d.ID] {
			out = append(out, d)
		}
	}
	return out, nil
}

// removeCell deletes every document of a cell, metadata included.
func removeCell(ctx context.Context, coll, low *mongo.Collection, cell string) error {
	for _, c := range []*mongo.Collection{coll, low} {
		if c == nil {
			continue
		}
		if _, err := c.DeleteMany(ctx, bson.M{"cell": cell}); err != nil {
			return fmt.Errorf("remove %s: %w", cell, err)
		}
	}
	return nil
}
