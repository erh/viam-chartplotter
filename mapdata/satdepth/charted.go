package satdepth

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	// Coarser charts put a sounding too far from where it was taken.
	chartedMaxScale = 25000
	// How far outside a region to look. Water much farther off can be murkier.
	chartedAroundDeg = 0.25
)

func (b *Builder) chartedFile() string { return filepath.Join(b.Dir, "charted.csv") }

// FetchCharted saves the soundings of the detailed charts in and around the
// regions that ask for them, for the next Build to use beside the boats'. It returns how many.
func (b *Builder) FetchCharted(ctx context.Context, charts *mongo.Collection) (int, error) {
	var lines []string
	for i := range b.Regions {
		box, ok := b.Regions[i].Box()
		if !ok || !b.Regions[i].ChartSoundings {
			continue
		}
		w, s, e, n := box[0]-chartedAroundDeg, box[1]-chartedAroundDeg, box[2]+chartedAroundDeg, box[3]+chartedAroundDeg
		// A corner every few degrees, as the sides follow great circles.
		ring := bson.A{}
		const sides = 8
		for j := 0; j <= sides; j++ {
			ring = append(ring, bson.A{w + (e-w)*float64(j)/sides, s})
		}
		for j := sides; j >= 0; j-- {
			ring = append(ring, bson.A{w + (e-w)*float64(j)/sides, n})
		}
		ring = append(ring, bson.A{w, s})
		cur, err := charts.Find(ctx, bson.M{
			"objectClass": "SOUNDG",
			"scale":       bson.M{"$gt": 0, "$lte": chartedMaxScale},
			"geometry":    bson.M{"$geoIntersects": bson.M{"$geometry": bson.M{"type": "Polygon", "coordinates": bson.A{ring}}}},
		}, options.Find().SetProjection(bson.M{"geometry.coordinates": 1, "attributes.DEPTHS": 1}))
		if err != nil {
			return 0, err
		}
		var docs []chartedDoc
		if err := cur.All(ctx, &docs); err != nil {
			return 0, err
		}
		for j := range docs {
			lines = append(lines, docs[j].lines()...)
		}
	}
	slices.Sort(lines)
	lines = slices.Compact(lines) // regions can overlap
	var buf bytes.Buffer
	buf.WriteString("lat,lon,depth\n")
	for _, l := range lines {
		buf.WriteString(l)
	}
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return 0, err
	}
	return len(lines), writeFile(b.chartedFile(), buf.Bytes())
}

// chartedDoc is a group of soundings. A lone one has a point's coordinates.
type chartedDoc struct {
	Geometry struct {
		Coordinates bson.A `bson:"coordinates"`
	} `bson:"geometry"`
	Attributes struct {
		Depths []float64 `bson:"DEPTHS"`
	} `bson:"attributes"`
}

func (d *chartedDoc) lines() []string {
	points := d.Geometry.Coordinates
	if len(points) > 0 {
		if _, lone := number(points[0]); lone {
			points = bson.A{points}
		}
	}
	if len(points) != len(d.Attributes.Depths) {
		return nil
	}
	var out []string
	for i, p := range points {
		at, ok := p.(bson.A)
		if !ok || len(at) < 2 {
			continue
		}
		lon, lonOK := number(at[0])
		lat, latOK := number(at[1])
		if lonOK && latOK {
			out = append(out, fmt.Sprintf("%.6f,%.6f,%.2f\n", lat, lon, d.Attributes.Depths[i]))
		}
	}
	return out
}
