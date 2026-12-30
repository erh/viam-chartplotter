package render

import (
	"testing"

	"github.com/beetlebugorg/s57/pkg/s57"
	"go.mongodb.org/mongo-driver/bson"
	"go.viam.com/test"
)

func square(cell, class string, scale int, x0, y0, x1, y1 float64) *mongoFeature {
	return &mongoFeature{
		id: cell + ":" + class, cell: cell, class: class, scale: scale,
		attrs: map[string]any{},
		bbox:  [4]float64{x0, y0, x1, y1},
		geom: s57.Geometry{Type: s57.GeometryTypePolygon, Coordinates: [][]float64{
			{x0, y0}, {x1, y0}, {x1, y1}, {x0, y1}, {x0, y0},
		}},
	}
}

func points(cell, class string, scale int, pts ...[]float64) *mongoFeature {
	return &mongoFeature{
		id: cell + ":" + class, cell: cell, class: class, scale: scale,
		attrs: map[string]any{},
		geom:  s57.Geometry{Type: s57.GeometryTypePoint, Coordinates: pts},
	}
}

func TestPaintOrderLocalCharts(t *testing.T) {
	order := func(fs ...*mongoFeature) []string {
		sortFeaturesForPaint(fs)
		var out []string
		for _, f := range fs {
			out = append(out, f.cell)
		}
		return out
	}
	// The last one painted is the one you see: the most detailed, NOAA on a tie.
	// The NOAA name sorts first, so only the tie rule can put it last.
	test.That(t, order(
		square("US4", "DEPARE", 80000, 0, 0, 1, 1),
		square("local:B", "DEPARE", 80000, 0, 0, 1, 1),
		square("local:FINE", "DEPARE", 20000, 0, 0, 1, 1),
		square("US2", "DEPARE", 1200000, 0, 0, 1, 1),
	), test.ShouldResemble, []string{"US2", "local:B", "US4", "local:FINE"})
}

func TestFilterLocalUnderNOAA(t *testing.T) {
	cover := []*mongoFeature{square("US4", "M_COVR", 80000, 0, 0, 1, 1)}
	in, out := []float64{0.5, 0.5}, []float64{2, 2}
	keep := func(f *mongoFeature, minScale int) bool {
		return len(filterLocalUnderNOAA([]*mongoFeature{f}, cover, minScale)) == 1
	}

	test.That(t, keep(points("local:A", "BOYLAT", 80000, in), 0), test.ShouldBeFalse)
	test.That(t, keep(points("local:A", "BOYLAT", 80000, out), 0), test.ShouldBeTrue)
	test.That(t, keep(points("local:A", "BOYLAT", 20000, in), 0), test.ShouldBeTrue)       // more detailed than NOAA
	test.That(t, keep(points("local:A", "BOYLAT", 200000, in), 100000), test.ShouldBeTrue) // NOAA cell isn't drawn at this zoom
	test.That(t, keep(points("local:A", "BOYLAT", 80000, in), 100000), test.ShouldBeFalse) // nor is the local one
	test.That(t, keep(points("US5", "BOYLAT", 80000, in), 0), test.ShouldBeTrue)
	test.That(t, keep(square("local:A", "DEPARE", 80000, 0.2, 0.2, 0.8, 0.8), 0), test.ShouldBeTrue)

	// A contour clipped to the NOAA cell ends exactly on its edge.
	line := points("local:A", "DEPCNT", 80000, []float64{0, 0.5}, in, []float64{1, 0.5})
	line.geom.Type = s57.GeometryTypeLineString
	test.That(t, keep(line, 0), test.ShouldBeFalse)
	line.geom.Coordinates = append(line.geom.Coordinates, out)
	test.That(t, keep(line, 0), test.ShouldBeTrue)

	noData := square("US4", "M_COVR", 80000, 0, 0, 1, 1)
	noData.attrs["CATCOV"] = "2"
	test.That(t, len(filterLocalUnderNOAA([]*mongoFeature{points("local:A", "BOYLAT", 80000, in)},
		[]*mongoFeature{noData}, 0)), test.ShouldEqual, 1)

	s := points("local:A", "SOUNDG", 80000, in, out)
	s.attrs["DEPTHS"] = bson.A{1.0, 9.0}
	got := filterLocalUnderNOAA([]*mongoFeature{s}, cover, 0)
	test.That(t, len(got), test.ShouldEqual, 1)
	test.That(t, got[0].geom.Coordinates, test.ShouldResemble, [][]float64{out})
	test.That(t, got[0].attrs["DEPTHS"], test.ShouldResemble, bson.A{9.0})
	test.That(t, len(s.geom.Coordinates), test.ShouldEqual, 2) // original untouched
}
