package osmingest

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.viam.com/test"
)

const testIndex = `{"features":[
 {"properties":{"id":"us/new-york","parent":"us","urls":{"pbf":"http://x/new-york-latest.osm.pbf"}}},
 {"properties":{"id":"us/us-virgin-islands","parent":"us","urls":{"pbf":"http://x/usvi.osm.pbf"}}},
 {"properties":{"id":"ontario","parent":"canada","urls":{"pbf":"http://x/ontario.osm.pbf"}}},
 {"properties":{"id":"yukon","parent":"canada","urls":{"poly":"http://x/yukon.poly"}}},
 {"properties":{"id":"central-america","urls":{"pbf":"http://x/ca.osm.pbf"}}}]}`

func TestResolveRegion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, testIndex)
	}))
	defer srv.Close()
	index, err := (&RegionSync{indexURL: srv.URL}).fetchIndex(context.Background())
	test.That(t, err, test.ShouldBeNil)

	// The keys must match what extracts loaded by hand are already called, or a
	// refresh would load a second copy.
	for name, key := range map[string]string{
		"us/new-york":          "us-new-york",
		"us-new-york":          "us-new-york",
		"us/us-virgin-islands": "us-us-virgin-islands",
		"ontario":              "canada-ontario",
		"canada-ontario":       "canada-ontario",
		"canada-yukon":         "canada-yukon",
		"central-america":      "central-america",
	} {
		e, err := resolveRegion(index, name)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, e.key(), test.ShouldEqual, key)
	}

	yukon, err := resolveRegion(index, "yukon")
	test.That(t, err, test.ShouldBeNil)
	test.That(t, yukon.URLs.PBF, test.ShouldEqual, "http://x/yukon-latest.osm.pbf")

	_, err = resolveRegion(index, "virgin-islands")
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "us/us-virgin-islands")
}

func TestDownloadChecksFile(t *testing.T) {
	body, downloads := "the extract", 0
	sum := md5.Sum([]byte(body))
	published := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if filepath.Ext(r.URL.Path) == ".md5" {
			if published == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, "%s  a-latest.osm.pbf\n", published)
			return
		}
		downloads++
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "a.osm.pbf")
	s := &RegionSync{}
	test.That(t, s.download(context.Background(), srv.URL+"/a", path), test.ShouldBeNil)
	got, err := os.ReadFile(path)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, string(got), test.ShouldEqual, body)

	// A file kept from a failed load isn't downloaded again.
	test.That(t, s.download(context.Background(), srv.URL+"/a", path), test.ShouldBeNil)
	test.That(t, downloads, test.ShouldEqual, 1)

	body = "cut sho"
	test.That(t, os.Remove(path), test.ShouldBeNil)
	test.That(t, s.download(context.Background(), srv.URL+"/a", path), test.ShouldNotBeNil)
	left, err := os.ReadDir(dir)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, left, test.ShouldBeEmpty)

	// Geofabrik doesn't always publish a checksum.
	published = ""
	test.That(t, s.download(context.Background(), srv.URL+"/a", path), test.ShouldBeNil)
}

func TestRegionDue(t *testing.T) {
	now := time.Now()
	test.That(t, regionMeta{}.due(DefaultRefresh), test.ShouldBeTrue)
	test.That(t, regionMeta{IngestedAt: now.Add(-time.Hour)}.due(DefaultRefresh), test.ShouldBeFalse)
	old := regionMeta{IngestedAt: now.Add(-60 * 24 * time.Hour)}
	test.That(t, old.due(DefaultRefresh), test.ShouldBeTrue)
	old.CheckedAt = now
	test.That(t, old.due(DefaultRefresh), test.ShouldBeFalse)
}

func TestSafeToPrune(t *testing.T) {
	test.That(t, safeToPrune(100, 105), test.ShouldBeTrue)
	test.That(t, safeToPrune(50, 100), test.ShouldBeFalse)
	test.That(t, safeToPrune(0, 0), test.ShouldBeFalse)
}
