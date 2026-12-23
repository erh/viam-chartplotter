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
	"go.viam.com/rdk/logging"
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

func (f *fakeGPS) sensor() movementsensor.MovementSensor {
	ms := inject.NewMovementSensor("gps")
	ms.PositionFunc = func(ctx context.Context, extra map[string]interface{}) (*geo.Point, float64, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return geo.NewPoint(f.lat, testAnchorLng), 0, f.err
	}
	return ms
}

func newTestAnchorAlarm(t *testing.T, gps *fakeGPS, path string, delay, gpsTimeout time.Duration) *anchorAlarm {
	t.Helper()
	get := func() movementsensor.MovementSensor { return nil }
	if gps != nil {
		get = gps.sensor
	}
	return startAnchorAlarm(get, path, delay, gpsTimeout, logging.NewTestLogger(t))
}

// do sends one of the alarm's DoCommands.
func (a *anchorAlarm) do(cmd map[string]interface{}) (map[string]interface{}, error) {
	r, _, err := a.command(cmd)
	return r, err
}

func waitForReading(t *testing.T, s *anchorAlarm, key string, want interface{}) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r := s.readings()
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
	gps := &fakeGPS{err: errors.New("no data for gps yet")}
	path := filepath.Join(t.TempDir(), "sub", "anchor.json")
	const delay = 100 * time.Millisecond
	s := newTestAnchorAlarm(t, gps, path, delay, time.Minute)

	if _, err := s.do(map[string]interface{}{"set_anchor": map[string]interface{}{}}); err == nil {
		t.Fatal("setting the anchor at the boat without GPS should fail")
	}
	for _, bad := range []map[string]interface{}{
		{"set_radius": 30.0},
		{"set_anchor": map[string]interface{}{"latitude": 41.0}},
		{"set_anchor": map[string]interface{}{"latitude": 95.0, "longitude": 0.0}},
		{"set_anchor": map[string]interface{}{"latitude": 41.0, "longitude": -71.0, "radius_m": 1.0}},
	} {
		if _, err := s.do(bad); err == nil {
			t.Fatalf("%v should have failed", bad)
		}
	}

	if _, ok, err := s.command(map[string]interface{}{"get_area": true}); ok || err != nil {
		t.Fatalf("someone else's command: %v %v", ok, err)
	}
	if r, err := s.do(map[string]interface{}{"anchor_status": true}); err != nil || r["armed"] != false {
		t.Fatalf("anchor_status: %v %v", r, err)
	}

	gps.set(testAnchorLat, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := s.do(map[string]interface{}{"set_anchor": map[string]interface{}{"radius_m": 40.0}})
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
	s.close()

	// The anchor survives a restart, and the alarm comes back by itself.
	s = newTestAnchorAlarm(t, gps, path, delay, time.Minute)
	if r := waitForReading(t, s, "alarm", true); r["radius_m"] != 40.0 {
		t.Fatalf("after restart: %v", r)
	}
	if r, err := s.do(map[string]interface{}{"clear_anchor": true}); err != nil || r["alarm"] != false {
		t.Fatalf("clear: %v %v", err, r)
	}
	s.close()
	s = newTestAnchorAlarm(t, gps, path, delay, time.Minute)
	defer s.close()
	waitForReading(t, s, "armed", false)
}

// With its movement sensor missing altogether the alarm still runs and says so.
func TestAnchorAlarmMissingMovementSensor(t *testing.T) {
	s := newTestAnchorAlarm(t, nil, filepath.Join(t.TempDir(), "anchor.json"), time.Second, 100*time.Millisecond)
	defer s.close()
	if _, err := s.do(map[string]interface{}{"set_anchor": map[string]interface{}{
		"latitude": testAnchorLat, "longitude": testAnchorLng,
	}}); err != nil {
		t.Fatal(err)
	}
	if r := waitForReading(t, s, "alarm", true); r["reason"] != anchorReasonNoGPS {
		t.Fatalf("reason: %v", r)
	}
}
