package render

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/x/mongo/driver/topology"
	"go.viam.com/rdk/logging"
	"go.viam.com/test"
)

// downCollection is a collection whose server refuses connections.
func downCollection(t *testing.T) *mongo.Collection {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	addr := l.Addr().String()
	test.That(t, l.Close(), test.ShouldBeNil)
	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI("mongodb://"+addr))
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return client.Database("test").Collection("noaa")
}

func TestChartRequestsReportDatabaseDown(t *testing.T) {
	r := NewENCRenderer(logging.NewTestLogger(t))
	r.SetNOAACollection(downCollection(t))
	cache, err := NewENCTileCache(t.TempDir())
	test.That(t, err, test.ShouldBeNil)
	mux := http.NewServeMux()
	NewENCHandlers(r, cache, nil, 6).Register(mux)

	cachedKey := tileCacheKey(ParseRenderStyle(""), false, false, parseSkipClasses(""))
	test.That(t, cache.Put(cachedKey, 6, 14, 1, 1, []byte("cached tile")), test.ShouldBeNil)

	start := time.Now()
	const bbox = "minLon=-65&minLat=18&maxLon=-64.9&maxLat=18.1"
	for _, req := range []*http.Request{
		httptest.NewRequest("GET", "/noaa-enc/autoroute?startLat=18.33&startLon=-64.92&endLat=18.34&endLon=-64.68", nil),
		httptest.NewRequest("POST", "/noaa-enc/optimize", strings.NewReader(`{"waypoints":[{"lat":18.33,"lng":-64.92},{"lat":18.34,"lng":-64.68}]}`)),
		httptest.NewRequest("GET", "/noaa-enc/search?q=montauk", nil),
		httptest.NewRequest("GET", "/noaa-enc/navaids?"+bbox, nil),
		httptest.NewRequest("GET", "/noaa-enc/structures?"+bbox, nil),
		httptest.NewRequest("GET", "/noaa-enc/tile/14/5233/7339.png", nil),
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		test.That(t, rec.Code, test.ShouldEqual, http.StatusServiceUnavailable)
		test.That(t, rec.Header().Get("Cache-Control"), test.ShouldEqual, "no-store")
		test.That(t, rec.Body.String(), test.ShouldContainSubstring, "chart database (MongoDB) is down")
	}
	// One ping's wait between them, not one timeout per query.
	test.That(t, time.Since(start), test.ShouldBeLessThan, 2*dbPingTimeout)

	// Tiles already on disk don't need the database.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/noaa-enc/tile/14/1/1.png", nil))
	test.That(t, rec.Code, test.ShouldEqual, http.StatusOK)
	test.That(t, rec.Body.String(), test.ShouldEqual, "cached tile")
}

func TestDBHealthRecoversAndIgnoresSlowness(t *testing.T) {
	var d dbHealth
	down := func(context.Context) error { return topology.ServerSelectionError{} }
	up := func(context.Context) error { return nil }
	slow := func(context.Context) error { return context.DeadlineExceeded }

	test.That(t, errors.Is(d.check(down), errChartDBDown), test.ShouldBeTrue)
	test.That(t, d.check(up), test.ShouldNotBeNil) // still inside the TTL
	d.checked = time.Now().Add(-2 * dbHealthTTL)
	test.That(t, d.check(up), test.ShouldBeNil)
	d.checked = time.Time{}
	test.That(t, d.check(slow), test.ShouldBeNil)
}
