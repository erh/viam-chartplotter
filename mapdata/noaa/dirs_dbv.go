package noaa

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/mongo"

	"github.com/erh/viam-chartplotter/mapdata/dbv"
)

// TiledCellPrefix marks local charts loaded from pre-cut tiles (.dbv files). A
// polygon of theirs ends at each tile edge whether or not the area does, so its
// outline must not be drawn.
const TiledCellPrefix = LocalCellPrefix + "dbv:"

// IsTiledCell reports whether a stored cell came from a pre-cut tiled chart.
func IsTiledCell(cell string) bool { return strings.HasPrefix(cell, TiledCellPrefix) }

// dbvParserVersion is part of a .dbv chart's fingerprint. Bump it to have files
// that are already loaded read again.
const dbvParserVersion = 1

// dbvDeepMetres is the least depth of a "deep" .dbv area. The file only separates
// deep water from the shelf.
const dbvDeepMetres = 250.0

// dbvSkipClasses are left out: chart metadata, and built-up areas and airports,
// which the OSM layer already shows in far more detail.
var dbvSkipClasses = map[string]bool{
	"M_COVR": true, "M_NSYS": true, "M_QUAL": true,
	"BUAARE": true, "AIRARE": true,
}

func ingestLocalDBV(ctx context.Context, coll, low *mongo.Collection, name, path string) (IngestStats, bool, error) {
	cell := TiledCellPrefix + name
	fingerprint, err := fileFingerprint(path)
	if err != nil {
		return IngestStats{}, false, err
	}
	fingerprint = fmt.Sprintf("dbv%d:%s", dbvParserVersion, fingerprint)
	meta, ok, err := LookupMeta(ctx, coll, cell)
	if err != nil {
		return IngestStats{}, false, err
	}
	if ok && meta.Fingerprint == fingerprint {
		return IngestStats{}, true, nil
	}

	f, err := dbv.Open(path)
	if err != nil {
		return IngestStats{}, false, err
	}
	defer f.Close()
	// Coarser levels are the same chart simplified, so only the best one is used.
	level, err := f.MaxLevel(ctx)
	if err != nil {
		return IngestStats{}, false, err
	}
	objects, err := f.Objects(ctx)
	if err != nil {
		return IngestStats{}, false, err
	}
	for _, o := range objects { // the class number and record name, of no use here
		delete(o.Attrs, "OBJL")
		delete(o.Attrs, "LNAM")
	}
	// Decode everything once before touching the database, so a file this can't
	// read never replaces a version that loaded.
	if err := f.EachTile(ctx, level, func(*dbv.Tile) error { return nil }); err != nil {
		return IngestStats{}, false, err
	}

	// There are far too many ids to prune against, so clear the old version. The
	// metadata goes with it, which makes an interrupted load start over.
	if err := removeCell(ctx, coll, low, cell); err != nil {
		return IngestStats{}, false, err
	}
	stats := IngestStats{Cells: 1}
	var batch []FeatureDoc
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if low != nil {
			if err := upsertLowZoomDocs(ctx, low, cell, batch); err != nil {
				return err
			}
		}
		applied, writeErrs, err := UpsertDocs(ctx, coll, batch, 0)
		stats.Docs += applied
		stats.WriteErrors += writeErrs
		batch = batch[:0]
		return err
	}
	err = f.EachTile(ctx, level, func(t *dbv.Tile) error {
		batch = append(batch, dbvTileDocs(cell, t, objects)...)
		if len(batch) >= 5000 {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return stats, false, err
	}
	if stats.Docs == 0 {
		return stats, false, errors.New("no usable features")
	}
	return stats, false, WriteMeta(ctx, coll, CellMeta{
		ID: "_meta:" + cell, Cell: cell, FeatureCount: stats.Docs, Fingerprint: fingerprint,
	})
}

// dbvTileDocs converts one tile to feature documents.
func dbvTileDocs(cell string, t *dbv.Tile, objects map[int64]dbv.Object) []FeatureDoc {
	var docs []FeatureDoc
	n := 0
	add := func(id int64, class string, attrs map[string]any, kind, geoType string, coords any, bbox [4]float64) {
		name, _ := attrs["OBJNAM"].(string)
		docs = append(docs, FeatureDoc{
			ID:   fmt.Sprintf("%s:%d-%d:%s:%d:%d", cell, t.Row, t.Col, class, id, n),
			Cell: cell, Scale: dbv.Scale(t.Level), UsageBand: 1,
			ObjectClass: class, FeatureID: id, Kind: kind, Name: name,
			MinZoom:    MinZoomForFeature(class, attrs),
			BBox:       bbox,
			Geometry:   map[string]any{"type": geoType, "coordinates": coords},
			Attributes: attrs,
		})
		n++
	}
	lookup := func(id int64) (dbv.Object, bool) {
		o, ok := objects[id]
		return o, ok && !dbvSkipClasses[o.Class]
	}

	isArea := map[int64]bool{}
	for _, a := range t.Areas {
		isArea[a.ID] = true
		o, ok := lookup(a.ID)
		if !ok {
			continue
		}
		attrs := o.Attrs
		if o.Class == "DEPARE" {
			if a.Depth == nil {
				continue // drawn again as a depth area, or ice with no depth
			}
			attrs = dbvDepthAttrs(o.Attrs, *a.Depth)
		}
		polys := a.Polygons()
		if slices.ContainsFunc(polys, dbv.Polygon.SelfCrosses) {
			// MongoDB refuses such an outline, so keep the triangles instead.
			bbox := emptyBBox()
			var tris [][][][]float64
			for _, tri := range a.Triangles() {
				ring := dbvCoords(t, tri[:], &bbox)
				tris = append(tris, [][][]float64{append(ring, ring[0])})
			}
			add(a.ID, o.Class, attrs, "polygon", "MultiPolygon", tris, bbox)
			continue
		}
		for _, poly := range polys {
			bbox := emptyBBox()
			rings := make([][][]float64, 0, len(poly))
			for _, r := range poly {
				ring := dbvCoords(t, r, &bbox)
				rings = append(rings, append(ring, ring[0]))
			}
			add(a.ID, o.Class, attrs, "polygon", "Polygon", rings, bbox)
		}
	}
	for _, l := range t.Lines {
		// An area's line is its outline, tile edges included.
		o, ok := lookup(l.ID)
		if !ok || isArea[l.ID] || o.Class == "DEPARE" || o.Class == "LNDARE" || len(l.Points) < 2 {
			continue
		}
		bbox := emptyBBox()
		add(l.ID, o.Class, o.Attrs, "line", "LineString", dbvCoords(t, l.Points, &bbox), bbox)
	}
	seen := map[int64]bool{}
	for _, m := range t.Marks {
		// One light has a mark for each of its sectors.
		o, ok := lookup(m.ID)
		if !ok || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		bbox := emptyBBox()
		add(m.ID, o.Class, o.Attrs, "point", "Point", dbvCoords(t, []dbv.Point{m.At}, &bbox)[0], bbox)
	}

	var at []dbv.Point
	var depths []float64
	for _, d := range t.Depths {
		if _, labelled := objects[d.ID]; !labelled {
			at = append(at, d.At)
			depths = append(depths, float64(d.Metres))
		}
	}
	if len(at) > 0 {
		bbox := emptyBBox()
		add(0, "SOUNDG", map[string]any{"DEPTHS": depths}, "point", "MultiPoint", dbvCoords(t, at, &bbox), bbox)
	}
	return docs
}

// dbvDepthAttrs gives a depth area its range. The file has no depths on its depth
// areas, only a shading code whose first byte is 50 on the shelf and 250 or more
// beyond it. Shoal soundings are common on the shelf, so its least depth is taken
// as zero, and it gets no greatest depth: the renderer shades overview zooms by the
// middle of the range, which would paint the banks as open water.
func dbvDepthAttrs(attrs map[string]any, code [2]byte) map[string]any {
	out := make(map[string]any, len(attrs)+2)
	for k, v := range attrs {
		out[k] = v
	}
	if code[0] >= 250 {
		out["DRVAL1"] = dbvDeepMetres
	} else {
		out["DRVAL1"] = 0.0
	}
	return out
}

func emptyBBox() [4]float64 { return [4]float64{180, 90, -180, -90} }

func dbvCoords(t *dbv.Tile, pts []dbv.Point, bbox *[4]float64) [][]float64 {
	out := make([][]float64, 0, len(pts)+1)
	for _, p := range pts {
		lon, lat := t.LonLat(p)
		out = append(out, []float64{lon, lat})
		bbox[0], bbox[1] = min(bbox[0], lon), min(bbox[1], lat)
		bbox[2], bbox[3] = max(bbox[2], lon), max(bbox[3], lat)
	}
	return out
}
