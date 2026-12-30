package noaa

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.viam.com/test"

	"github.com/erh/viam-chartplotter/mapdata/dbv"
	"github.com/erh/viam-chartplotter/mapdata/dbv/dbvtest"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	test.That(t, os.MkdirAll(filepath.Dir(path), 0o755), test.ShouldBeNil)
	test.That(t, os.WriteFile(path, []byte(content), 0o644), test.ShouldBeNil)
}

func TestFindChartFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "b", "BS5AAAAA.000"), "x")
	write(t, filepath.Join(dir, "b", "BS5AAAAA.001"), "x")
	write(t, filepath.Join(dir, "a.000"), "x")
	write(t, filepath.Join(dir, "c.dbv"), "x")
	write(t, filepath.Join(dir, "WORLD.KAP"), "x")
	write(t, filepath.Join(dir, "readme.txt"), "x")

	link := filepath.Join(t.TempDir(), "link")
	test.That(t, os.Symlink(dir, link), test.ShouldBeNil)

	for _, root := range []string{dir, link} {
		cells, unsupported, err := findChartFiles(root)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(cells), test.ShouldEqual, 3)
		test.That(t, filepath.Base(cells[0]), test.ShouldEqual, "a.000")
		test.That(t, filepath.Base(cells[1]), test.ShouldEqual, "BS5AAAAA.000")
		test.That(t, filepath.Base(cells[2]), test.ShouldEqual, "c.dbv")
		test.That(t, len(unsupported), test.ShouldEqual, 1)
		test.That(t, filepath.Base(unsupported[0]), test.ShouldEqual, "WORLD.KAP")
	}

	_, _, err := findChartFiles(filepath.Join(dir, "missing"))
	test.That(t, err, test.ShouldNotBeNil)
}

func TestFileFingerprint(t *testing.T) {
	dir := t.TempDir()
	single := filepath.Join(dir, "WORLD.dbv")
	write(t, single, "x")
	before, err := fileFingerprint(single)
	test.That(t, err, test.ShouldBeNil)
	write(t, single, "xy")
	after, err := fileFingerprint(single)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, after, test.ShouldNotEqual, before)

	base := filepath.Join(dir, "CELL.000")
	write(t, base, "x")
	first, err := fileFingerprint(base)
	test.That(t, err, test.ShouldBeNil)

	write(t, filepath.Join(dir, "OTHER.001"), "x")
	write(t, filepath.Join(dir, "CELL.txt"), "x")
	same, err := fileFingerprint(base)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, same, test.ShouldEqual, first)

	// A new update file changes the chart even though the base file didn't.
	write(t, filepath.Join(dir, "CELL.001"), "x")
	updated, err := fileFingerprint(base)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, updated, test.ShouldNotEqual, first)
}

// TestIngestDirs runs the whole pass against a throwaway database. It writes, so
// it uses its own variable rather than MONGO_URI, which points at live data:
//
//	MONGO_TEST_URI=mongodb://localhost:27017 ENC_TEST_CELL=/path/US4MD81M.000 go test ./mapdata/noaa -run TestIngestDirs
func TestIngestDirs(t *testing.T) {
	uri, cellPath := os.Getenv("MONGO_TEST_URI"), os.Getenv("ENC_TEST_CELL")
	if uri == "" || cellPath == "" {
		t.Skip("set MONGO_TEST_URI and ENC_TEST_CELL to run")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	test.That(t, err, test.ShouldBeNil)
	defer client.Disconnect(ctx) //nolint:errcheck
	db := client.Database(fmt.Sprintf("dirs_test_%d", time.Now().UnixNano()))
	defer db.Drop(ctx) //nolint:errcheck
	coll, low := OpenCollection(db), OpenLowZoomCollection(db)
	test.That(t, EnsureIndexes(ctx, coll), test.ShouldBeNil)
	test.That(t, EnsureLowZoomIndex(ctx, low), test.ShouldBeNil)

	raw, err := os.ReadFile(cellPath)
	test.That(t, err, test.ShouldBeNil)
	one, two := t.TempDir(), t.TempDir()
	write(t, filepath.Join(one, "sub", "XX4LOCAL.000"), string(raw))
	write(t, filepath.Join(two, "xx4local.000"), string(raw))
	write(t, filepath.Join(two, "BROKEN.000"), "not a chart")
	write(t, filepath.Join(two, "WORLD.kap"), "x")
	dirs := []string{one, filepath.Join(two, "missing"), two}
	count := func(c *mongo.Collection, f bson.M) int64 {
		n, err := c.CountDocuments(ctx, f)
		test.That(t, err, test.ShouldBeNil)
		return n
	}
	mine := bson.M{"cell": "local:XX4LOCAL"}

	st, err := IngestDirs(ctx, coll, low, dirs, t.Logf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, st.Cells, test.ShouldEqual, 1)
	test.That(t, st.Docs, test.ShouldBeGreaterThan, 100)
	test.That(t, st.Duplicates, test.ShouldEqual, 1)
	test.That(t, len(st.Unsupported), test.ShouldEqual, 1)
	test.That(t, len(st.Errors), test.ShouldEqual, 2) // the missing dir and the broken file
	test.That(t, count(coll, mine), test.ShouldBeGreaterThan, 100)
	test.That(t, count(low, mine), test.ShouldBeGreaterThan, 0)

	st, err = IngestDirs(ctx, coll, low, dirs, t.Logf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, st.Cells, test.ShouldEqual, 0)
	test.That(t, st.Unchanged, test.ShouldEqual, 1)

	// Once NOAA publishes the cell, its version replaces the local one.
	_, err = IngestCellFile(ctx, coll, "XX4LOCAL", cellPath)
	test.That(t, err, test.ShouldBeNil)
	published := count(coll, bson.M{"cell": "XX4LOCAL"})
	st, err = IngestDirs(ctx, coll, low, dirs, t.Logf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, st.NOAAWins, test.ShouldEqual, 1)
	test.That(t, count(coll, mine), test.ShouldEqual, 0)
	test.That(t, count(low, mine), test.ShouldEqual, 0)
	test.That(t, count(coll, bson.M{"cell": "XX4LOCAL"}), test.ShouldEqual, published)
}

func TestDBVTileDocs(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "WORLD.dbv")
	test.That(t, dbvtest.Write(path, 145, 73), test.ShouldBeNil)
	f, err := dbv.Open(path)
	test.That(t, err, test.ShouldBeNil)
	defer f.Close()
	objects, err := f.Objects(ctx)
	test.That(t, err, test.ShouldBeNil)
	var docs []FeatureDoc
	test.That(t, f.EachTile(ctx, 8, func(tl *dbv.Tile) error {
		docs = append(docs, dbvTileDocs(TiledCellPrefix+"WORLD", tl, objects)...)
		return nil
	}), test.ShouldBeNil)

	byClass := map[string][]FeatureDoc{}
	ids := map[string]bool{}
	for _, d := range docs {
		byClass[d.ObjectClass] = append(byClass[d.ObjectClass], d)
		test.That(t, ids[d.ID], test.ShouldBeFalse)
		ids[d.ID] = true
		test.That(t, IsLocalCell(d.Cell), test.ShouldBeTrue)
	}
	depare := byClass["DEPARE"]
	test.That(t, len(depare), test.ShouldEqual, 2)
	test.That(t, depare[0].Attributes["DRVAL1"], test.ShouldEqual, 250.0)
	test.That(t, depare[1].Attributes["DRVAL1"], test.ShouldEqual, 0.0) // the shelf has shoals
	test.That(t, depare[1].Attributes["DRVAL2"], test.ShouldBeNil)
	test.That(t, len(byClass["LNDARE"]), test.ShouldEqual, 1)
	test.That(t, byClass["DEPCNT"][0].Kind, test.ShouldEqual, "line")
	test.That(t, len(byClass["LIGHTS"]), test.ShouldEqual, 1) // drawn twice in the file
	test.That(t, byClass["WRECKS"][0].Name, test.ShouldEqual, "Sapona")
	test.That(t, byClass["SOUNDG"][0].Attributes["DEPTHS"], test.ShouldResemble, []float64{18})
	test.That(t, len(byClass["BUAARE"]), test.ShouldEqual, 0)
}

func TestIngestDBV(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		t.Skip("set MONGO_TEST_URI to run")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	test.That(t, err, test.ShouldBeNil)
	defer client.Disconnect(ctx) //nolint:errcheck
	db := client.Database(fmt.Sprintf("dbv_test_%d", time.Now().UnixNano()))
	defer db.Drop(ctx) //nolint:errcheck
	coll, low := OpenCollection(db), OpenLowZoomCollection(db)
	test.That(t, EnsureIndexes(ctx, coll), test.ShouldBeNil)
	test.That(t, EnsureLowZoomIndex(ctx, low), test.ShouldBeNil)

	dir := t.TempDir()
	test.That(t, dbvtest.Write(filepath.Join(dir, "WORLD.dbv"), 145, 73), test.ShouldBeNil)
	st, err := IngestDirs(ctx, coll, low, []string{dir}, t.Logf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, st.Errors, test.ShouldBeEmpty)
	test.That(t, st.WriteErrors, test.ShouldEqual, 0)
	test.That(t, st.Docs, test.ShouldEqual, 7)
	n, err := low.CountDocuments(ctx, bson.M{"objectClass": "DEPARE"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, 2)

	st, err = IngestDirs(ctx, coll, low, []string{dir}, t.Logf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, st.Unchanged, test.ShouldEqual, 1)

	// A damaged replacement leaves the loaded chart alone.
	write(t, filepath.Join(dir, "WORLD.dbv"), "damaged")
	st, err = IngestDirs(ctx, coll, low, []string{dir}, t.Logf)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(st.Errors), test.ShouldEqual, 1)
	n, err = coll.CountDocuments(ctx, bson.M{"objectClass": "DEPARE"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, n, test.ShouldEqual, 2)
}
