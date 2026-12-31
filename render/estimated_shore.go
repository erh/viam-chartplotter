package render

import (
	"context"
	"image"
	"math"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// The satellite images have 10 m pixels, so docks and boats make a marina basin
// look like land. OpenStreetMap's shoreline is drawn much finer, so where it says
// a spot is water in a basin, the estimate's land there becomes estDepthShore:
// water of unknown depth, painted as the shallowest. Only sheltered water counts.
// In the open, land that OpenStreetMap lacks may be a real rock and stays.
const (
	estDepthShore = 252

	estShoreMinZoom = 13
	estShoreRays    = 16
	estShoreMinHits = 9   // rays that must reach a shore for a spot to be in a basin
	estShoreReachM  = 250 // how far they look
	estShoreBlock   = 2   // pixels
	estShoreTimeout = 5 * time.Second
)

// shoreSegment is a piece of shoreline in tile pixels, with land on its left as
// seen on the map.
type shoreSegment struct{ ax, ay, bx, by float64 }

// basinTile returns the estimate with land in sheltered water marked as water.
func (r *ENCRenderer) basinTile(g *image.Gray, z int, minLon, minLat, maxLon, maxLat float64,
	project func(lon, lat float64) (float64, float64),
) *image.Gray {
	if g == nil || r.osm == nil || r.osm.Overview == nil || z < estShoreMinZoom || !hasBasinCandidate(g) {
		return g
	}
	padLat := estShoreReachM / 111000.0
	padLon := padLat / math.Cos((minLat+maxLat)/2*math.Pi/180)
	lines, err := r.shorelines(minLon-padLon, minLat-padLat, maxLon+padLon, maxLat+padLat)
	if err != nil {
		if r.logger != nil {
			r.logger.Warnf("estimated depth: shoreline: %v", err)
		}
		return g
	}
	reach := padLat / (maxLat - minLat) * 256
	return markBasins(g, shoreSegments(lines, project, reach), reach)
}

func basinCandidate(v uint8) bool {
	_, ok := estimateDM(v)
	return !ok
}

func hasBasinCandidate(g *image.Gray) bool {
	for _, v := range g.Pix {
		if basinCandidate(v) {
			return true
		}
	}
	return false
}

// shorelines returns OpenStreetMap's shorelines in a box, as [lon, lat] lines
// with land on the left.
func (r *ENCRenderer) shorelines(minLon, minLat, maxLon, maxLat float64) ([][][]float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), estShoreTimeout)
	defer cancel()
	cur, err := r.osm.Overview.Find(ctx, bson.M{
		"class":        "water",
		"tags.natural": "coastline",
		"geometry": bson.M{"$geoIntersects": bson.M{"$geometry": bson.M{
			"type": "Polygon",
			"coordinates": [][][]float64{{
				{minLon, minLat}, {maxLon, minLat}, {maxLon, maxLat}, {minLon, maxLat}, {minLon, minLat},
			}},
		}}},
	}, options.Find().SetProjection(bson.M{"geometry": 1}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var lines [][][]float64
	for cur.Next(ctx) {
		var doc struct {
			Geometry struct {
				Type        string        `bson:"type"`
				Coordinates bson.RawValue `bson:"coordinates"`
			} `bson:"geometry"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		switch doc.Geometry.Type {
		case "LineString":
			var line [][]float64
			if err := doc.Geometry.Coordinates.Unmarshal(&line); err != nil {
				return nil, err
			}
			lines = append(lines, line)
		case "Polygon":
			var rings [][][]float64
			if err := doc.Geometry.Coordinates.Unmarshal(&rings); err != nil {
				return nil, err
			}
			if len(rings) > 0 {
				lines = append(lines, landOnLeft(rings[0]))
			}
		}
	}
	return lines, cur.Err()
}

// landOnLeft turns an island's ring counterclockwise.
func landOnLeft(ring [][]float64) [][]float64 {
	area := 0.0
	for i := 1; i < len(ring); i++ {
		area += ring[i-1][0]*ring[i][1] - ring[i][0]*ring[i-1][1]
	}
	if area >= 0 {
		return ring
	}
	out := make([][]float64, len(ring))
	for i, c := range ring {
		out[len(ring)-1-i] = c
	}
	return out
}

func shoreSegments(lines [][][]float64, project func(lon, lat float64) (float64, float64), reach float64) []shoreSegment {
	lo, hi := -reach, 256+reach
	var out []shoreSegment
	for _, line := range lines {
		for i := 1; i < len(line); i++ {
			ax, ay := project(line[i-1][0], line[i-1][1])
			bx, by := project(line[i][0], line[i][1])
			if max(ax, bx) < lo || min(ax, bx) > hi || max(ay, by) < lo || min(ay, by) > hi {
				continue
			}
			out = append(out, shoreSegment{ax, ay, bx, by})
		}
	}
	return out
}

func markBasins(g *image.Gray, shore []shoreSegment, reach float64) *image.Gray {
	if len(shore) < 2 {
		return g
	}
	out := image.NewGray(g.Rect)
	copy(out.Pix, g.Pix)
	for y0 := 0; y0 < 256; y0 += estShoreBlock {
		for x0 := 0; x0 < 256; x0 += estShoreBlock {
			candidate := false
			for py := y0; py < y0+estShoreBlock; py++ {
				for px := x0; px < x0+estShoreBlock; px++ {
					candidate = candidate || basinCandidate(depthCode(g, px, py))
				}
			}
			if !candidate || !inBasin(shore, float64(x0)+estShoreBlock/2.0, float64(y0)+estShoreBlock/2.0, reach) {
				continue
			}
			for py := y0; py < y0+estShoreBlock; py++ {
				for px := x0; px < x0+estShoreBlock; px++ {
					if basinCandidate(depthCode(g, px, py)) {
						out.Pix[py*out.Stride+px] = estDepthShore
					}
				}
			}
		}
	}
	return out
}

// inBasin reports whether a spot is water with shore most of the way around it.
// It looks in every direction for the nearest shore. One that shows its land side
// means the spot itself is on land.
func inBasin(shore []shoreSegment, x, y, reach float64) bool {
	hits, misses := 0, 0
	for i := range estShoreRays {
		// Off the axes, so a ray doesn't run along a square dock.
		sin, cos := math.Sincos((float64(i) + 0.37) * 2 * math.Pi / estShoreRays)
		nearest, water := reach, false
		for _, s := range shore {
			// How far each end is from the ray, and then how far along it they cross.
			da := (s.ay-y)*cos - (s.ax-x)*sin
			db := (s.by-y)*cos - (s.bx-x)*sin
			if (da > 0) == (db > 0) {
				continue
			}
			f := da / (da - db)
			along := (s.ax+f*(s.bx-s.ax)-x)*cos + (s.ay+f*(s.by-s.ay)-y)*sin
			if along >= 0 && along < nearest {
				// Down is positive here, so the map's left is where this is negative.
				nearest, water = along, (s.bx-s.ax)*(y-s.ay)-(s.by-s.ay)*(x-s.ax) > 0
			}
		}
		switch {
		case nearest == reach:
			misses++
		case !water:
			return false
		default:
			hits++
		}
		if misses > estShoreRays-estShoreMinHits {
			return false
		}
	}
	return hits >= estShoreMinHits
}
