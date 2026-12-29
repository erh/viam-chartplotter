package render

import (
	"context"

	"go.mongodb.org/mongo-driver/bson"

	"github.com/erh/viam-chartplotter/mapdata/noaa"
)

// dropLocalUnderNOAA removes marks, lines and soundings of charts loaded from a
// directory (noaa.IngestDirs) wherever a NOAA cell at least as detailed covers
// the same water. Depth and land areas don't need this, because paint order
// already lets the better one win per pixel, but symbols and soundings from two
// charts of the same place would otherwise draw on top of each other.
//
// minScale is the finest cell scale drawn at this zoom: a NOAA cell too detailed
// to be drawn here must not blank out a local chart that would be.
//
// Views without local features return untouched and cost no extra query.
func (r *ENCRenderer) dropLocalUnderNOAA(ctx context.Context, features []*mongoFeature, minLon, minLat, maxLon, maxLat float64, minScale int) []*mongoFeature {
	local := false
	for _, f := range features {
		if noaa.IsLocalCell(f.cell) {
			local = true
			break
		}
	}
	if !local {
		return features
	}
	cover, err := r.queryFeaturesClasses(ctx, minLon, minLat, maxLon, maxLat, noaa.ClassQuery{
		Classes:    []string{"M_COVR"},
		Projection: bson.M{"objectClass": 1, "cell": 1, "scale": 1, "geometry": 1, "bbox": 1, "attributes": 1},
	})
	if err != nil {
		// Doubled symbols are better than a missing chart.
		if r.logger != nil {
			r.logger.Warnf("noaa coverage query: %v", err)
		}
		return features
	}
	return filterLocalUnderNOAA(features, cover, minScale)
}

// coverArea is one NOAA cell's data coverage.
type coverArea struct {
	scale int
	bbox  [4]float64
	rings [][][]float64
}

// coverEdgeEps is how close to the coverage edge (degrees, about a metre) still
// counts as covered. Contours and areas clipped to a cell end exactly on it.
const coverEdgeEps = 1e-5

func (c coverArea) contains(pt []float64) bool {
	if len(pt) < 2 || pt[0] < c.bbox[0]-coverEdgeEps || pt[0] > c.bbox[2]+coverEdgeEps ||
		pt[1] < c.bbox[1]-coverEdgeEps || pt[1] > c.bbox[3]+coverEdgeEps {
		return false
	}
	if pointNearCoverBoundary(pt[0], pt[1], c.rings, coverEdgeEps) {
		return true
	}
	in := false
	for _, ring := range c.rings {
		for i, j := 0, len(ring)-1; i < len(ring); j, i = i, i+1 {
			a, b := ring[i], ring[j]
			if (a[1] > pt[1]) != (b[1] > pt[1]) &&
				pt[0] < (b[0]-a[0])*(pt[1]-a[1])/(b[1]-a[1])+a[0] {
				in = !in
			}
		}
	}
	return in
}

func filterLocalUnderNOAA(features, cover []*mongoFeature, minScale int) []*mongoFeature {
	var areas []coverArea
	for _, f := range cover {
		if noaa.IsLocalCell(f.cell) {
			continue
		}
		if v, ok := f.attrs["CATCOV"]; ok && int(numAttr(v)) != 1 {
			continue
		}
		areas = append(areas, coverArea{scale: f.scale, bbox: f.bbox, rings: splitRings(f.geom.Coordinates)})
	}
	if len(areas) == 0 {
		return features
	}

	out := make([]*mongoFeature, 0, len(features))
	for _, f := range features {
		if !noaa.IsLocalCell(f.cell) || isLandClass(f.class) || isWaterBaseClass(f.class) || f.class == "M_COVR" {
			out = append(out, f)
			continue
		}
		covered := func(pt []float64) bool {
			for _, a := range areas {
				drawn := a.scale >= minScale || f.scale < minScale
				if drawn && a.scale <= f.scale && a.contains(pt) {
					return true
				}
			}
			return false
		}
		if f.class == "SOUNDG" {
			if f = uncoveredSoundings(f, covered); f != nil {
				out = append(out, f)
			}
			continue
		}
		for _, pt := range f.geom.Coordinates {
			if !covered(pt) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// uncoveredSoundings keeps the soundings of a multi-point feature that aren't
// covered, along with their depths, which are held in a parallel DEPTHS list.
// Returns nil when none are left.
func uncoveredSoundings(f *mongoFeature, covered func([]float64) bool) *mongoFeature {
	coords := f.geom.Coordinates
	depths := asArr(f.attrs["DEPTHS"])
	paired := len(depths) == len(coords)
	var pts [][]float64
	var kept bson.A
	for i, pt := range coords {
		if covered(pt) {
			continue
		}
		pts = append(pts, pt)
		if paired {
			kept = append(kept, depths[i])
		}
	}
	switch len(pts) {
	case 0:
		return nil
	case len(coords):
		return f
	}
	c := *f
	c.geom.Coordinates = pts
	c.attrs = make(map[string]any, len(f.attrs))
	for k, v := range f.attrs {
		c.attrs[k] = v
	}
	if paired {
		c.attrs["DEPTHS"] = kept
	}
	return &c
}
