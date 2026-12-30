package dbv_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.viam.com/test"

	"github.com/erh/viam-chartplotter/mapdata/dbv"
	"github.com/erh/viam-chartplotter/mapdata/dbv/dbvtest"
)

func open(t *testing.T) *dbv.File {
	t.Helper()
	dir := t.TempDir()
	test.That(t, dbvtest.Write(filepath.Join(dir, "a.dbv"), 145, 73), test.ShouldBeNil)
	path := filepath.Join(dir, "my chart?#%.dbv") // needs escaping in a URI
	test.That(t, os.Rename(filepath.Join(dir, "a.dbv"), path), test.ShouldBeNil)
	f, err := dbv.Open(path)
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestReadChart(t *testing.T) {
	ctx := context.Background()
	f := open(t)
	level, err := f.MaxLevel(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, level, test.ShouldEqual, 8)

	objects, err := f.Objects(ctx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, objects[dbvtest.ContourID], test.ShouldResemble,
		dbv.Object{Class: "DEPCNT", Attrs: map[string]any{"OBJL": 43, "VALDCO": 200.0}})
	// VALSOU isn't flagged as present, so it must not be read.
	test.That(t, objects[dbvtest.WreckID], test.ShouldResemble,
		dbv.Object{Class: "WRECKS", Attrs: map[string]any{"CATWRK": 2, "OBJNAM": "Sapona"}})

	var tiles []*dbv.Tile
	test.That(t, f.EachTile(ctx, level, func(tl *dbv.Tile) error { tiles = append(tiles, tl); return nil }), test.ShouldBeNil)
	test.That(t, len(tiles), test.ShouldEqual, 1)
	tl := tiles[0]
	test.That(t, []int{tl.Level, tl.Row, tl.Col}, test.ShouldResemble, []int{8, 145, 73})
	test.That(t, len(tl.Areas), test.ShouldEqual, 3)
	test.That(t, tl.Areas[0].Depth, test.ShouldBeNil)
	test.That(t, *tl.Areas[1].Depth, test.ShouldResemble, [2]byte{0xfa, 0xff})
	test.That(t, *tl.Areas[2].Depth, test.ShouldResemble, [2]byte{0x32, 0xfa})
	test.That(t, tl.Lines, test.ShouldResemble,
		[]dbv.Line{{ID: dbvtest.ContourID, Points: []dbv.Point{{X: 32768}, {X: 32768, Y: 65535}}}})
	test.That(t, len(tl.Marks), test.ShouldEqual, 3)
	test.That(t, tl.Marks[1], test.ShouldResemble, dbv.Mark{ID: dbvtest.WreckID, At: dbv.Point{X: 40000, Y: 40000}})
	test.That(t, tl.Texts[0].Text, test.ShouldEqual, "Nassau")
	test.That(t, tl.Depths[0].Metres, test.ShouldEqual, 18)
	test.That(t, tl.Depths[1].ID, test.ShouldEqual, dbvtest.ContourID)
}

func TestPolygons(t *testing.T) {
	f := open(t)
	test.That(t, f.EachTile(context.Background(), 8, func(tl *dbv.Tile) error {
		// The deep area goes round the island, so it is one outline with a hole.
		deep := tl.Areas[1].Polygons()
		test.That(t, len(deep), test.ShouldEqual, 1)
		test.That(t, len(deep[0]), test.ShouldEqual, 2)
		test.That(t, len(deep[0][0]), test.ShouldEqual, 4)
		test.That(t, len(deep[0][1]), test.ShouldEqual, 4)
		land := tl.Areas[0].Polygons()
		test.That(t, len(land), test.ShouldEqual, 1)
		test.That(t, len(land[0]), test.ShouldEqual, 1)
		return nil
	}), test.ShouldBeNil)
}

func TestLonLat(t *testing.T) {
	// Nassau's label in the real file. On a spherical grid this comes out at
	// 24.92 N, well south of the island.
	tl := dbv.Tile{Level: 8, Row: 146, Col: 73}
	_, south := tl.LonLat(dbv.Point{})
	_, north := tl.LonLat(dbv.Point{Y: 65535})
	test.That(t, south, test.ShouldBeLessThan, 25.06)
	test.That(t, north, test.ShouldBeGreaterThan, 25.06)
	lon, lat := (&dbv.Tile{}).LonLat(dbv.Point{X: 32768, Y: 32768})
	test.That(t, lon, test.ShouldAlmostEqual, 0, 0.01)
	test.That(t, lat, test.ShouldAlmostEqual, 0, 0.01)
}

func TestOpenRejectsOtherFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.dbv")
	test.That(t, os.WriteFile(path, []byte("not sqlite"), 0o644), test.ShouldBeNil)
	_, err := dbv.Open(path)
	test.That(t, err, test.ShouldNotBeNil)
	_, err = dbv.Open(filepath.Join(t.TempDir(), "missing.dbv"))
	test.That(t, err, test.ShouldNotBeNil)
}

func TestSelfCrosses(t *testing.T) {
	sq := []dbv.Point{{X: 0, Y: 0}, {X: 10, Y: 0}, {X: 10, Y: 10}, {X: 0, Y: 10}}
	hole := []dbv.Point{{X: 2, Y: 2}, {X: 2, Y: 4}, {X: 4, Y: 4}}
	test.That(t, dbv.Polygon{sq}.SelfCrosses(), test.ShouldBeFalse)
	test.That(t, dbv.Polygon{sq, hole}.SelfCrosses(), test.ShouldBeFalse)
	test.That(t, dbv.Polygon{sq, {{X: 5, Y: 5}, {X: 5, Y: 8}, {X: 15, Y: 6}}}.SelfCrosses(), test.ShouldBeTrue)
	test.That(t, dbv.Polygon{{sq[0], sq[2], sq[1], sq[3]}}.SelfCrosses(), test.ShouldBeTrue) // bow tie
	// A corner touching the middle of another side.
	test.That(t, dbv.Polygon{sq, {{X: 5, Y: 0}, {X: 4, Y: 3}, {X: 6, Y: 3}}}.SelfCrosses(), test.ShouldBeTrue)
}
