package vc

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	geo "github.com/kellydunn/golang-geo"

	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/inject"
)

const testAnchorLat, testAnchorLng = 41.0, -71.0

// north returns the latitude m metres north of the test anchor.
func north(m float64) float64 {
	return testAnchorLat + m/111194.93
}

// anchorSim drives an anchorWatch one second at a time.
type anchorSim struct {
	t   *testing.T
	w   anchorWatch
	now time.Time
}

func newAnchorSim(t *testing.T, radius float64) *anchorSim {
	s := &anchorSim{t: t, now: time.Unix(1_800_000_000, 0)}
	s.w = anchorWatch{delay: defaultAnchorDelay, gpsTimeout: defaultAnchorGPSTimeout}
	s.w.setAnchor(&anchorPoint{Lat: testAnchorLat, Lng: testAnchorLng, RadiusM: radius, SetAt: s.now}, s.now)
	return s
}

// at holds the boat m metres from the anchor for secs seconds.
func (s *anchorSim) at(m float64, secs int) {
	for i := 0; i < secs; i++ {
		s.now = s.now.Add(time.Second)
		s.w.fix(north(m), testAnchorLng, s.now)
	}
}

func (s *anchorSim) want(alarm bool, reason string) {
	s.t.Helper()
	r := s.w.readings(s.now)
	if r["alarm"] != alarm || r["reason"] != reason {
		s.t.Fatalf("want alarm=%v reason=%q, got %v", alarm, reason, r)
	}
}

func TestAnchorWatchDragging(t *testing.T) {
	s := newAnchorSim(t, 50)
	s.at(40, 300)
	s.want(false, "")

	// Repeated short jumps outside never add up to an alarm.
	for i := 0; i < 20; i++ {
		s.at(80, 10)
		s.at(40, 1)
	}
	s.want(false, "")

	s.at(60, 15)
	s.want(false, "")
	s.at(60, 1)
	s.want(true, anchorReasonDragging)

	// A single fix back inside doesn't silence it; staying inside does.
	s.at(40, 1)
	s.at(60, 1)
	s.want(true, anchorReasonDragging)
	s.at(40, 16)
	s.want(false, "")

	if got := s.w.readings(s.now)["max_distance_m"].(float64); got < 79 || got > 81 {
		t.Fatalf("max_distance_m = %v, want ~80", got)
	}
}

func TestAnchorWatchGPSLoss(t *testing.T) {
	s := newAnchorSim(t, 50)
	s.now = s.now.Add(61 * time.Second)
	s.want(true, anchorReasonNoGPS) // never had a fix

	s.at(10, 1)
	s.want(false, "")
	s.now = s.now.Add(60 * time.Second)
	s.want(false, "")
	s.now = s.now.Add(time.Second)
	s.want(true, anchorReasonNoGPS)

	// Losing GPS while dragging keeps saying dragging.
	s.at(90, 20)
	s.now = s.now.Add(5 * time.Minute)
	s.want(true, anchorReasonDragging)
}

func TestAnchorWatchChangingRadius(t *testing.T) {
	s := newAnchorSim(t, 50)
	s.at(80, 20)
	s.want(true, anchorReasonDragging)

	a := *s.w.anchor
	a.RadiusM = 70
	s.w.setAnchor(&a, s.now)
	s.want(true, anchorReasonDragging)

	b := a
	b.RadiusM = 100
	s.w.setAnchor(&b, s.now)
	s.want(false, "")

	s.w.setAnchor(nil, s.now)
	if r := s.w.readings(s.now); r["armed"] != false || r["alarm"] != false {
		t.Fatalf("cleared: %v", r)
	}
}

// fakeGPS is a movement sensor whose position the test moves.
type fakeGPS struct {
	mu  sync.Mutex
	lat float64
	err error
}

func (f *fakeGPS) set(lat float64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lat, f.err = lat, err
}

func startAnchorAlarm(t *testing.T, gps *fakeGPS, cfg *AnchorAlarmConfig) sensor.Sensor {
	t.Helper()
	deps := resource.Dependencies{}
	if gps != nil {
		ms := inject.NewMovementSensor("gps")
		ms.PositionFunc = func(ctx context.Context, extra map[string]interface{}) (*geo.Point, float64, error) {
			gps.mu.Lock()
			defer gps.mu.Unlock()
			return geo.NewPoint(gps.lat, testAnchorLng), 0, gps.err
		}
		deps[movementsensor.Named("gps")] = ms
	}
	conf := resource.Config{Name: "anchor-alarm", API: sensor.API, Model: AnchorAlarmModel, ConvertedAttributes: cfg}
	s, err := newAnchorAlarm(context.Background(), deps, conf, logging.NewTestLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitForReading(t *testing.T, s sensor.Sensor, key string, want interface{}) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := s.Readings(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if r[key] == want {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never became %v: %v", key, want, r)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAnchorAlarmEndToEnd(t *testing.T) {
	ctx := context.Background()
	gps := &fakeGPS{err: errors.New("no data for gps yet")}
	cfg := &AnchorAlarmConfig{
		MovementSensor: "gps", DelayS: 0.1, DataPath: filepath.Join(t.TempDir(), "sub", "anchor.json"),
	}
	s := startAnchorAlarm(t, gps, cfg)

	if _, err := s.DoCommand(ctx, map[string]interface{}{"set_anchor": map[string]interface{}{}}); err == nil {
		t.Fatal("setting the anchor at the boat without GPS should fail")
	}
	for _, bad := range []map[string]interface{}{
		{"set_radius": 30.0},
		{"set_anchor": map[string]interface{}{"latitude": 41.0}},
		{"set_anchor": map[string]interface{}{"latitude": 95.0, "longitude": 0.0}},
		{"set_anchor": map[string]interface{}{"latitude": 41.0, "longitude": -71.0, "radius_m": 1.0}},
		{"get_area": true},
	} {
		if _, err := s.DoCommand(ctx, bad); err == nil {
			t.Fatalf("%v should have failed", bad)
		}
	}

	gps.set(testAnchorLat, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := s.DoCommand(ctx, map[string]interface{}{"set_anchor": map[string]interface{}{"radius_m": 40.0}})
		if err == nil {
			if r["armed"] != true || r["radius_m"] != 40.0 || r["anchor_latitude"] != testAnchorLat {
				t.Fatalf("set_anchor: %v", r)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	gps.set(north(100), nil)
	if r := waitForReading(t, s, "alarm", true); r["reason"] != anchorReasonDragging {
		t.Fatalf("reason: %v", r)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// The anchor survives a restart, and the alarm comes back by itself.
	s = startAnchorAlarm(t, gps, cfg)
	if r := waitForReading(t, s, "alarm", true); r["radius_m"] != 40.0 {
		t.Fatalf("after restart: %v", r)
	}
	if r, err := s.DoCommand(ctx, map[string]interface{}{"clear_anchor": true}); err != nil || r["alarm"] != false {
		t.Fatalf("clear: %v %v", err, r)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	s = startAnchorAlarm(t, gps, cfg)
	defer s.Close(ctx)
	waitForReading(t, s, "armed", false)
}

// With its movement sensor missing altogether the alarm still runs and says so.
func TestAnchorAlarmMissingMovementSensor(t *testing.T) {
	ctx := context.Background()
	s := startAnchorAlarm(t, nil, &AnchorAlarmConfig{
		MovementSensor: "gps", GPSTimeoutS: 0.1, DataPath: filepath.Join(t.TempDir(), "anchor.json"),
	})
	defer s.Close(ctx)
	if _, err := s.DoCommand(ctx, map[string]interface{}{"set_anchor": map[string]interface{}{
		"latitude": testAnchorLat, "longitude": testAnchorLng,
	}}); err != nil {
		t.Fatal(err)
	}
	if r := waitForReading(t, s, "alarm", true); r["reason"] != anchorReasonNoGPS {
		t.Fatalf("reason: %v", r)
	}
}

func TestAnchorAlarmValidate(t *testing.T) {
	_, opt, err := (&AnchorAlarmConfig{MovementSensor: "gps"}).Validate("p")
	if err != nil || len(opt) != 1 || opt[0] != "gps" {
		t.Fatalf("minimal config: %v %v", opt, err)
	}
	for _, bad := range []AnchorAlarmConfig{
		{},
		{MovementSensor: "gps", RadiusM: 1},
		{MovementSensor: "gps", DelayS: -1},
		{MovementSensor: "gps", GPSTimeoutS: -1},
	} {
		if _, _, err := bad.Validate("p"); err == nil {
			t.Errorf("%+v should be invalid", bad)
		}
	}
}
