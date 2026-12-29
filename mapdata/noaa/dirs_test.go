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
	write(t, filepath.Join(dir, "WORLD.DBV"), "x")
	write(t, filepath.Join(dir, "readme.txt"), "x")

	link := filepath.Join(t.TempDir(), "link")
	test.That(t, os.Symlink(dir, link), test.ShouldBeNil)

	for _, root := range []string{dir, link} {
		cells, unsupported, err := findChartFiles(root)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(cells), test.ShouldEqual, 2)
		test.That(t, filepath.Base(cells[0]), test.ShouldEqual, "a.000")
		test.That(t, filepath.Base(cells[1]), test.ShouldEqual, "BS5AAAAA.000")
		test.That(t, len(unsupported), test.ShouldEqual, 1)
		test.That(t, filepath.Base(unsupported[0]), test.ShouldEqual, "WORLD.DBV")
	}

	_, _, err := findChartFiles(filepath.Join(dir, "missing"))
	test.That(t, err, test.ShouldNotBeNil)
}

func TestFileFingerprint(t *testing.T) {
	dir := t.TempDir()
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
	write(t, filepath.Join(two, "WORLD.dbv"), "x")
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
