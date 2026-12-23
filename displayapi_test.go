package vc

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	geo "github.com/kellydunn/golang-geo"

	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/navigation"
	"go.viam.com/rdk/testutils/inject"
	rutils "go.viam.com/rdk/utils"
)

func displayAPIServer(t *testing.T, api *DisplayAPI) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	api.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func getJSON(t *testing.T, url string, wantStatus int) map[string]any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		t.Fatalf("GET %s = %d, want %d", url, resp.StatusCode, wantStatus)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDisplayAPIState(t *testing.T) {
	ms := &inject.MovementSensor{
		PositionFunc: func(ctx context.Context, extra map[string]interface{}) (*geo.Point, float64, error) {
			return geo.NewPoint(40.7, -74.0), 0, nil
		},
		LinearVelocityFunc: func(ctx context.Context, extra map[string]interface{}) (r3.Vector, error) {
			return r3.Vector{Y: 5.0}, nil // m/s northward
		},
		CompassHeadingFunc: func(ctx context.Context, extra map[string]interface{}) (float64, error) {
			return 87.5, nil
		},
		ReadingsFunc: func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
			return map[string]interface{}{"Course Over Ground": 91.0}, nil
		},
	}
	depth := &inject.Sensor{
		ReadingsFunc: func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
			return map[string]interface{}{"Depth": 10.0}, nil // meters
		},
	}
	api := &DisplayAPI{logger: logging.NewTestLogger(t), ms: ms, depth: depth}
	srv := displayAPIServer(t, api)

	out := getJSON(t, srv.URL+"/api/state", http.StatusOK)
	if out["lat"] != 40.7 || out["lng"] != -74.0 {
		t.Fatalf("bad position: %v", out)
	}
	if sog := out["sog_kn"].(float64); sog < 9.7 || sog > 9.8 { // 5 m/s ≈ 9.72 kn
		t.Fatalf("bad sog: %v", sog)
	}
	if out["heading_deg"] != 87.5 || out["cog_deg"] != 91.0 {
		t.Fatalf("bad heading/cog: %v", out)
	}
	if d := out["depth_ft"].(float64); d < 32.8 || d > 32.9 { // 10 m ≈ 32.8 ft
		t.Fatalf("bad depth: %v", d)
	}
}

func TestDisplayAPIStateUnconfigured(t *testing.T) {
	api := &DisplayAPI{logger: logging.NewTestLogger(t)}
	srv := displayAPIServer(t, api)
	getJSON(t, srv.URL+"/api/state", http.StatusServiceUnavailable)
	getJSON(t, srv.URL+"/api/route", http.StatusServiceUnavailable)
	// info always works and reports nothing configured
	out := getJSON(t, srv.URL+"/api/info", http.StatusOK)
	if out["state"] != false || out["route"] != false {
		t.Fatalf("bad info: %v", out)
	}
}

func TestDisplayAPIRoute(t *testing.T) {
	routeSensor := &inject.Sensor{
		ReadingsFunc: func(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
			return map[string]interface{}{
				"Destination Latitude":      41.0,
				"Destination Longitude":     -73.5,
				"Distance to Waypoint":      1852.0,
				"Waypoint Closing Velocity": 3.0,
				"Unrelated":                 "ignored",
			}, nil
		},
	}
	nav := fakeRouteNav(navPoint{Lat: 40.0, Lng: -73.0}, navPoint{Lat: 41.0, Lng: -73.5})
	api := &DisplayAPI{logger: logging.NewTestLogger(t), route: routeSensor, nav: nav}
	srv := displayAPIServer(t, api)

	out := getJSON(t, srv.URL+"/api/route", http.StatusOK)
	if out["distance_to_waypoint_m"] != 1852.0 || out["closing_velocity_m_s"] != 3.0 {
		t.Fatalf("bad route: %v", out)
	}
	if out["destination_lat"] != 41.0 || out["destination_lng"] != -73.5 {
		t.Fatalf("bad destination: %v", out)
	}
	wps := out["waypoints"].([]any)
	if len(wps) != 1 {
		t.Fatalf("bad waypoints: %v", out["waypoints"])
	}
	wp := wps[0].(map[string]any)
	if wp["lat"] != 41.0 || wp["lng"] != -73.5 {
		t.Fatalf("bad waypoint: %v", wp)
	}
}

func TestDisplayAPICamera(t *testing.T) {
	// A camera that serves PNG-less raw JPEG bytes: the handler should
	// pass them through untouched.
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil); err != nil {
		t.Fatal(err)
	}
	jpg := buf.Bytes()
	ni, err := camera.NamedImageFromBytes(jpg, "cam1", rutils.MimeTypeJPEG, data.Annotations{})
	if err != nil {
		t.Fatal(err)
	}
	cam := &inject.Camera{
		ImagesFunc: func(ctx context.Context, filterSourceNames []string, extra map[string]interface{},
		) ([]camera.NamedImage, resource.ResponseMetadata, error) {
			return []camera.NamedImage{ni}, resource.ResponseMetadata{}, nil
		},
	}
	api := &DisplayAPI{
		logger:      logging.NewTestLogger(t),
		cameras:     map[string]camera.Camera{"cam1": cam},
		cameraNames: []string{"cam1"},
	}
	srv := displayAPIServer(t, api)

	// info lists the camera
	out := getJSON(t, srv.URL+"/api/info", http.StatusOK)
	if cams := out["cameras"].([]any); len(cams) != 1 || cams[0] != "cam1" {
		t.Fatalf("bad cameras: %v", out["cameras"])
	}

	// with and without .jpg suffix
	for _, path := range []string{"/api/camera/cam1.jpg", "/api/camera/cam1"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body := make([]byte, len(jpg)+16)
		n, _ := resp.Body.Read(body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != rutils.MimeTypeJPEG {
			t.Fatalf("GET %s content-type = %q", path, ct)
		}
		if !bytes.Equal(body[:n], jpg) {
			t.Fatalf("GET %s: bytes not passed through (got %d, want %d)", path, n, len(jpg))
		}
	}

	// unknown camera 404s and names the known ones
	out = getJSON(t, srv.URL+"/api/camera/nope.jpg", http.StatusNotFound)
	if out["error"] != "unknown camera" {
		t.Fatalf("bad 404 body: %v", out)
	}
}

func TestDisplayAPITrack(t *testing.T) {
	ms := &inject.MovementSensor{}
	api := &DisplayAPI{logger: logging.NewTestLogger(t), ms: ms}
	api.recordTrackPoint(trackPoint{Lat: 39.0, Lng: -72.0, Ts: 1000})
	api.recordTrackPoint(trackPoint{Lat: 39.1, Lng: -72.1, Ts: 2000})
	srv := displayAPIServer(t, api)

	out := getJSON(t, srv.URL+"/api/track", http.StatusOK)
	pts := out["points"].([]any)
	if len(pts) != 2 {
		t.Fatalf("expected 2 points, got %v", out)
	}
	first := pts[0].(map[string]any)
	if first["lat"] != 39.0 || first["lng"] != -72.0 || first["ts"] != 1000.0 {
		t.Fatalf("bad first point: %v", first)
	}

	// Points older than the retention window get pruned on append.
	old := trackPoint{Lat: 1, Lng: 1, Ts: 1000}
	api2 := &DisplayAPI{logger: logging.NewTestLogger(t), ms: ms}
	api2.recordTrackPoint(old)
	api2.recordTrackPoint(trackPoint{Lat: 2, Lng: 2, Ts: 1000 + trackKeep.Milliseconds() + 1})
	if len(api2.track) != 1 || api2.track[0].Lat != 2 {
		t.Fatalf("expected old point pruned, got %v", api2.track)
	}

	// No movement sensor → 503.
	api3 := &DisplayAPI{logger: logging.NewTestLogger(t)}
	srv3 := displayAPIServer(t, api3)
	getJSON(t, srv3.URL+"/api/track", http.StatusServiceUnavailable)
}

func TestTrackSeedQuery(t *testing.T) {
	start := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	q := trackSeedQuery("loc1", "robot1", "remote:garmin", start)
	if len(q) != 4 {
		t.Fatalf("expected 4 stages, got %d", len(q))
	}
	match := q[0]["$match"].(map[string]any)
	if match["component_name"] != "garmin" {
		t.Fatalf("expected remote prefix stripped, got %v", match["component_name"])
	}
	if match["robot_id"] != "robot1" || match["location_id"] != "loc1" || match["method_name"] != "Position" {
		t.Fatalf("bad match: %v", match)
	}

	// Without a location or robot id the keys are omitted entirely.
	q2 := trackSeedQuery("", "", "garmin", start)
	m2 := q2[0]["$match"].(map[string]any)
	if _, ok := m2["location_id"]; ok {
		t.Fatal("expected no location_id key")
	}
	if _, ok := m2["robot_id"]; ok {
		t.Fatal("expected no robot_id key")
	}
}

func TestRemoteCredentials(t *testing.T) {
	// Single credentials object.
	id, key := remoteCredentials(map[string]any{
		"auth": map[string]any{
			"entity":      "key-id-1",
			"credentials": map[string]any{"type": "api-key", "payload": "secret1"},
		},
	})
	if id != "key-id-1" || key != "secret1" {
		t.Fatalf("got %q/%q", id, key)
	}
	// Credentials array + entity on the credential itself.
	id, key = remoteCredentials(map[string]any{
		"auth": map[string]any{
			"credentials": []any{map[string]any{"payload": "secret2", "entity": "key-id-2"}},
		},
	})
	if id != "key-id-2" || key != "secret2" {
		t.Fatalf("got %q/%q", id, key)
	}
	// No auth block.
	if id, key = remoteCredentials(map[string]any{"address": "x"}); id != "" || key != "" {
		t.Fatalf("expected empty, got %q/%q", id, key)
	}
}

func TestLocationIDFromRemoteAddress(t *testing.T) {
	for addr, want := range map[string]string{
		"cm90-garmin1-main.rphjbz36x7.viam.cloud": "rphjbz36x7",
		"192.168.1.5:8080":                        "",
		"garmin.local":                            "",
		"a.b.c.d.viam.cloud":                      "",
	} {
		if got := locationIDFromRemoteAddress(addr); got != want {
			t.Fatalf("locationIDFromRemoteAddress(%q) = %q, want %q", addr, got, want)
		}
	}
}

func TestTrackPointsFromRows(t *testing.T) {
	ts := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	rows := []map[string]any{
		{"ts": ts, "pos": map[string]any{"coordinate": map[string]any{"latitude": 39.1, "longitude": -72.4}}},
		{"ts": ts, "pos": map[string]any{"coordinate": map[string]any{"latitude": 0.0, "longitude": 0.0}}}, // null island
		{"ts": "not a time", "pos": map[string]any{}},                                                      // malformed
		{"ts": ts.Add(time.Minute), "pos": map[string]any{"coordinate": map[string]any{"latitude": 39.2, "longitude": -72.5}}},
	}
	pts := trackPointsFromRows(rows)
	if len(pts) != 2 {
		t.Fatalf("expected 2 valid points, got %v", pts)
	}
	if pts[0].Lat != 39.1 || pts[0].Ts != ts.UnixMilli() {
		t.Fatalf("bad first point: %v", pts[0])
	}
	if pts[1].Lat != 39.2 {
		t.Fatalf("bad second point: %v", pts[1])
	}
}

func TestChartplotterConfigValidate(t *testing.T) {
	cfg := &ChartplotterConfig{
		MovementSensor: "gps",
		RouteSensor:    "route",
		Cameras:        []string{"bow", "stern"},
	}
	req, opt, err := cfg.Validate("")
	if err != nil {
		t.Fatal(err)
	}
	if len(req) != 0 {
		t.Fatalf("expected no required deps, got %v", req)
	}
	want := []string{"gps", "route", "bow", "stern"}
	if len(opt) != len(want) {
		t.Fatalf("optional deps = %v, want %v", opt, want)
	}
	for i := range want {
		if opt[i] != want[i] {
			t.Fatalf("optional deps = %v, want %v", opt, want)
		}
	}
}

// fakeRouteNav is a nav service whose status is an active route goal over
// pts with the first one already reached.
func fakeRouteNav(pts ...navPoint) *inject.NavigationService {
	return &inject.NavigationService{
		GetNavigationStatusFunc: func(ctx context.Context, extra map[string]interface{}) (navigation.Status, error) {
			g := &navGoal{Mode: goalModeRoute, RouteName: "Run", Waypoints: pts, Index: 1, State: goalActive}
			return navigation.Status{Goal: goalStatus(g, navPoint{}, false)}, nil
		},
	}
}

func TestDisplayAPIAnchor(t *testing.T) {
	bare := displayAPIServer(t, &DisplayAPI{logger: logging.NewTestLogger(t)})
	getJSON(t, bare.URL+"/api/anchor", http.StatusServiceUnavailable)

	api := &DisplayAPI{logger: logging.NewTestLogger(t), ms: (&fakeGPS{lat: testAnchorLat}).sensor()}
	api.anchor = startAnchorAlarm(api.anchorGPS, filepath.Join(t.TempDir(), "anchor.json"),
		time.Second, time.Minute, api.logger)
	t.Cleanup(api.Close)
	res := &chartplotterResource{api: api}
	if _, err := res.DoCommand(context.Background(), map[string]any{"set_anchor": map[string]any{
		"latitude": testAnchorLat, "longitude": testAnchorLng, "radius_m": 40.0,
	}}); err != nil {
		t.Fatal(err)
	}
	out := getJSON(t, displayAPIServer(t, api).URL+"/api/anchor", http.StatusOK)
	if out["armed"] != true || out["alarm"] != false || out["radius_m"] != 40.0 {
		t.Fatalf("bad anchor: %v", out)
	}

	// The alerting sensor mirrors it, and errors once the chartplotter is gone.
	s := &anchorSensor{}
	if r, err := s.Readings(context.Background(), nil); err != nil || r["armed"] != true {
		t.Fatalf("sensor: %v %v", r, err)
	}
	api.anchor.close()
	api.anchor = nil
	if r, err := s.Readings(context.Background(), nil); err == nil {
		t.Fatalf("sensor without a chartplotter: %v", r)
	}
}
