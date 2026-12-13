package vc

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/golang/geo/r3"
	geo "github.com/kellydunn/golang-geo"
	"github.com/pkg/errors"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/testutils/inject"
)

func TestBearingDegrees(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		aLat, aLng, bLat, bLng float64
		want                   float64
	}{
		{"north", 41, -71, 42, -71, 0},
		{"south", 41, -71, 40, -71, 180},
		{"east on equator", 0, 10, 0, 11, 90},
		{"west on equator", 0, 10, 0, 9, 270},
	} {
		if got := bearingDegrees(tc.aLat, tc.aLng, tc.bLat, tc.bLng); math.Abs(got-tc.want) > 1e-6 {
			t.Errorf("%s: bearing = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Northeast at mid-latitude: between 0 and 90.
	if got := bearingDegrees(41, -71, 41.1, -70.9); got <= 0 || got >= 90 {
		t.Errorf("northeast bearing = %v", got)
	}
	if d := headingDelta(350, 10); d != 20 {
		t.Errorf("headingDelta(350, 10) = %v, want 20", d)
	}
}

// tick runs one arrival check and then one steering tick, as the two loops
// would.
func tick(t *testing.T, svc *navService) {
	t.Helper()
	if err := svc.checkArrival(context.Background()); err != nil {
		t.Fatal(err)
	}
	svc.steer(context.Background())
}

// recordingBase is an inject.Base that records Spin angles and Stops.
func recordingBase() (*inject.Base, *[]float64, *int) {
	b := inject.NewBase("autopilot")
	var spins []float64
	stops := 0
	b.SpinFunc = func(ctx context.Context, angleDeg, degsPerSec float64, extra map[string]interface{}) error {
		if degsPerSec == 0 {
			return errors.New("nav must not Spin at 0 deg/s (that means stop)")
		}
		spins = append(spins, angleDeg)
		return nil
	}
	b.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		stops++
		return nil
	}
	return b, &spins, &stops
}

func TestTurnDegrees(t *testing.T) {
	for _, tc := range []struct{ from, to, want float64 }{
		{90, 0, 90},    // east -> north: 90 left
		{0, 90, -90},   // north -> east: 90 right
		{10, 350, 20},  // short way across north, left
		{350, 10, -20}, // short way across north, right
		{0, 180, 180},  // dead astern: (-180, 180]
		{45, 45, 0},
	} {
		if got := turnDegrees(tc.from, tc.to); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("turnDegrees(%v, %v) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestNavSteersBaseTowardNextWaypoint(t *testing.T) {
	ctx := context.Background()
	at := navPoint{Lat: 41.0, Lng: -71.0}
	b, spins, stops := recordingBase()
	// boat() reports compass heading 090.
	svc := &navService{logger: logging.NewTestLogger(t), store: tempStore(t), ms: boat(&at), base: b}

	// No goal: nothing sent, nothing to stop.
	tick(t, svc)
	if len(*spins) != 0 || *stops != 0 {
		t.Fatalf("idle tick: spins=%v stops=%d", *spins, *stops)
	}

	// Route due north while pointing east: turn 90 left.
	startRoute(t, svc, navPoint{Lat: 41.5, Lng: -71.0}, navPoint{Lat: 41.5, Lng: -70.5})
	tick(t, svc)
	if len(*spins) != 1 || math.Abs((*spins)[0]-90) > 1e-6 {
		t.Fatalf("spins = %v, want [90]", *spins)
	}

	// Arrive at the first waypoint: the same tick steers for the second,
	// which is roughly east — already the heading, so a small turn.
	at = navPoint{Lat: 41.5, Lng: -71.0}
	tick(t, svc)
	if got := (*spins)[len(*spins)-1]; math.Abs(got) > 10 {
		t.Fatalf("after arrival spin = %v, want ~0", got)
	}

	// Cancel stops the base once; later ticks send nothing.
	if _, err := svc.Cancel(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if *stops != 1 {
		t.Fatalf("stops after cancel = %d, want 1", *stops)
	}
	n := len(*spins)
	tick(t, svc)
	if len(*spins) != n || *stops != 1 {
		t.Fatalf("tick after cancel: spins %d->%d, stops=%d", n, len(*spins), *stops)
	}
}

// End to end: nav steering a real n2k-base that shares nav's movement
// sensor tells the autopilot to hold the bearing to the waypoint itself.
func TestNavSteersN2KBaseToBearing(t *testing.T) {
	at := navPoint{Lat: 41.0, Lng: -71.0}
	ms := boat(&at)
	sender := &fakeN2KSender{}
	nb := &n2kBase{logger: logging.NewTestLogger(t), sender: sender, ms: ms, dst: -1}
	svc := &navService{logger: logging.NewTestLogger(t), store: tempStore(t), ms: ms, base: nb}

	wp := navPoint{Lat: 41.3, Lng: -70.6}
	startRoute(t, svc, wp)
	tick(t, svc)
	if len(sender.cmds) != 1 {
		t.Fatalf("sender got %d commands, want 1", len(sender.cmds))
	}
	got := sender.cmds[0]["fields"].(map[string]interface{})["Heading-To-Steer (Course)"].(float64)
	want := bearingDegrees(at.Lat, at.Lng, wp.Lat, wp.Lng)
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("autopilot told %v, want bearing %v", got, want)
	}
}

func TestNavSendWaypointsForwardsToBase(t *testing.T) {
	ctx := context.Background()
	b := inject.NewBase("autopilot")
	var got map[string]interface{}
	b.DoFunc = func(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
		got = cmd
		return map[string]interface{}{"ok": true}, nil
	}
	svc := &navService{logger: logging.NewTestLogger(t), store: tempStore(t), base: b}

	if _, err := svc.DoCommand(ctx, map[string]interface{}{"send_waypoints": true}); err == nil || !strings.Contains(err.Error(), "no waypoints") {
		t.Fatalf("expected no-waypoints error, got %v", err)
	}

	startRoute(t, svc, navPoint{Lat: 41.1631, Lng: -71.5784}, navPoint{Lat: 41.2042, Lng: -71.5511})
	if _, err := svc.DoCommand(ctx, map[string]interface{}{
		"send_waypoints_n2k": map[string]interface{}{"route_name": "Test Route"},
	}); err != nil {
		t.Fatal(err)
	}
	payload := got["send_waypoints"].(map[string]interface{})
	if payload["route_name"] != "Test Route" {
		t.Fatalf("route_name not forwarded: %v", payload)
	}
	wps := payload["waypoints"].([]interface{})
	if len(wps) != 2 || wps[0].(map[string]interface{})["lat"] != 41.1631 {
		t.Fatalf("waypoints = %v", wps)
	}

	// No base configured.
	svc = &navService{logger: logging.NewTestLogger(t), store: tempStore(t)}
	if _, err := svc.DoCommand(ctx, map[string]interface{}{"send_waypoints": true}); err == nil || !strings.Contains(err.Error(), "no base") {
		t.Fatalf("expected no-base error, got %v", err)
	}
}

func TestVelocityCommand(t *testing.T) {
	// On course: full speed, no turn.
	lin, ang := velocityCommand(0, 2)
	if math.Abs(lin-2000) > 1e-9 || ang != 0 {
		t.Fatalf("on course: lin=%v ang=%v", lin, ang)
	}
	// Small error: proportional turn the right way, slightly slower.
	lin, ang = velocityCommand(10, 2)
	if ang != 10*steerTurnGain || lin >= 2000 || lin < 1900 {
		t.Fatalf("10° left: lin=%v ang=%v", lin, ang)
	}
	lin, ang = velocityCommand(-10, 2)
	if ang != -10*steerTurnGain || lin < 1900 {
		t.Fatalf("10° right: lin=%v ang=%v", lin, ang)
	}
	// Big error: turn rate capped.
	if _, ang = velocityCommand(60, 2); ang != steerMaxTurnDegsPerSec {
		t.Fatalf("60° left: ang=%v, want cap %v", ang, steerMaxTurnDegsPerSec)
	}
	if _, ang = velocityCommand(-60, 2); ang != -steerMaxTurnDegsPerSec {
		t.Fatalf("60° right: ang=%v", ang)
	}
	// Waypoint behind the beam: turn without moving forward.
	if lin, ang = velocityCommand(120, 2); lin != 0 || ang != steerMaxTurnDegsPerSec {
		t.Fatalf("120° left: lin=%v ang=%v", lin, ang)
	}
	if lin, _ = velocityCommand(180, 2); lin != 0 {
		t.Fatalf("dead astern: lin=%v", lin)
	}
}

type velocityCall struct{ lin, ang r3.Vector }

// drivenBase is an inject.Base that records SetVelocity calls and Stops, and
// fails the test on Spin (drive mode must not use it).
func drivenBase(t *testing.T) (*inject.Base, *[]velocityCall, *int) {
	b := inject.NewBase("boat")
	var calls []velocityCall
	stops := 0
	b.SetVelocityFunc = func(ctx context.Context, lin, ang r3.Vector, extra map[string]interface{}) error {
		calls = append(calls, velocityCall{lin, ang})
		return nil
	}
	b.SpinFunc = func(ctx context.Context, angleDeg, degsPerSec float64, extra map[string]interface{}) error {
		t.Error("drive mode called Spin")
		return nil
	}
	b.StopFunc = func(ctx context.Context, extra map[string]interface{}) error {
		stops++
		return nil
	}
	return b, &calls, &stops
}

func TestNavDrivesBaseWithSpeed(t *testing.T) {
	ctx := context.Background()
	at := navPoint{Lat: 41.0, Lng: -71.0}
	b, calls, stops := drivenBase(t)
	// boat() reports compass heading 090.
	svc := &navService{logger: logging.NewTestLogger(t), store: tempStore(t), ms: boat(&at), base: b, speedMPS: 1.5}

	// Waypoint due east, dead ahead: full speed, no turn.
	startRoute(t, svc, navPoint{Lat: 41.0, Lng: -70.5}, navPoint{Lat: 41.5, Lng: -70.5})
	tick(t, svc)
	if len(*calls) != 1 {
		t.Fatalf("SetVelocity calls = %d, want 1", len(*calls))
	}
	c := (*calls)[0]
	if math.Abs(c.lin.Y-1500) > 1 || math.Abs(c.ang.Z) > 0.5 || c.lin.X != 0 {
		t.Fatalf("dead ahead: %+v", c)
	}

	// Arrive: next waypoint is due north, 90° to the left -> turn left at the
	// cap without driving forward.
	at = navPoint{Lat: 41.0, Lng: -70.5}
	tick(t, svc)
	c = (*calls)[len(*calls)-1]
	if c.lin.Y != 0 || c.ang.Z != steerMaxTurnDegsPerSec {
		t.Fatalf("waypoint abeam to port: %+v", c)
	}

	// Losing the position fix stops the driven base.
	svc.ms.(*inject.MovementSensor).PositionFunc = func(ctx context.Context, extra map[string]interface{}) (*geo.Point, float64, error) {
		return nil, 0, errors.New("no fix")
	}
	n := len(*calls)
	svc.steer(ctx)
	if *stops != 1 || len(*calls) != n {
		t.Fatalf("after fix loss: stops=%d calls %d->%d", *stops, n, len(*calls))
	}
	// Fix back: driving resumes.
	svc.ms = boat(&at)
	svc.steer(ctx)
	if len(*calls) != n+1 {
		t.Fatalf("after fix regained: calls %d->%d", n, len(*calls))
	}

	// Reaching the last waypoint finishes the route and stops the base.
	at = navPoint{Lat: 41.5, Lng: -70.5}
	tick(t, svc)
	if *stops != 2 {
		t.Fatalf("stops after finishing route = %d, want 2", *stops)
	}
}

func TestNavCloseStopsDrivenBase(t *testing.T) {
	ctx := context.Background()
	at := navPoint{Lat: 41.0, Lng: -71.0}
	b, calls, stops := drivenBase(t)
	svc := &navService{logger: logging.NewTestLogger(t), store: tempStore(t), ms: boat(&at), base: b, speedMPS: 1}
	startRoute(t, svc, navPoint{Lat: 41.0, Lng: -70.5})
	svc.steer(ctx)
	if len(*calls) != 1 {
		t.Fatalf("SetVelocity calls = %d", len(*calls))
	}
	if err := svc.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if *stops != 1 {
		t.Fatalf("stops after Close = %d, want 1", *stops)
	}
}

func TestNavConfigSpeed(t *testing.T) {
	if _, _, err := (&NavConfig{MovementSensor: "gps", SpeedKnots: 2}).Validate("nav"); err == nil {
		t.Fatal("expected error: speed_knots without base")
	}
	if _, _, err := (&NavConfig{MovementSensor: "gps", Base: "boat", SpeedKnots: -1}).Validate("nav"); err == nil {
		t.Fatal("expected error: negative speed_knots")
	}
	if _, _, err := (&NavConfig{MovementSensor: "gps", Base: "boat", SpeedKnots: 201}).Validate("nav"); err == nil || !strings.Contains(err.Error(), "impossible") {
		t.Fatalf("expected impossible-speed error, got %v", err)
	}
	for _, kn := range []float64{2, 200} {
		if _, _, err := (&NavConfig{MovementSensor: "gps", Base: "boat", SpeedKnots: kn}).Validate("nav"); err != nil {
			t.Fatalf("%v knots: %v", kn, err)
		}
	}
	if got := 1 * metersPerSecPerKnot; math.Abs(got-0.5144) > 1e-4 {
		t.Fatalf("1 knot = %v m/s", got)
	}
}

func TestNavConfigBaseRequiresMovementSensor(t *testing.T) {
	if _, _, err := (&NavConfig{Base: "autopilot"}).Validate("nav"); err == nil {
		t.Fatal("expected error: base without movement_sensor")
	}
	deps, _, err := (&NavConfig{Base: "autopilot", MovementSensor: "gps"}).Validate("nav")
	if err != nil || len(deps) != 2 {
		t.Fatalf("deps=%v err=%v", deps, err)
	}
}

func TestNavConfigArrivalRadius(t *testing.T) {
	for _, m := range []float64{0, 1, 2, 50, 500} {
		if _, _, err := (&NavConfig{MovementSensor: "gps", ArrivalRadiusM: m}).Validate("nav"); err != nil {
			t.Errorf("arrival_radius_m %v should be valid: %v", m, err)
		}
	}
	for _, m := range []float64{-1, 0.5, math.NaN()} {
		if _, _, err := (&NavConfig{MovementSensor: "gps", ArrivalRadiusM: m}).Validate("nav"); err == nil {
			t.Errorf("arrival_radius_m %v should be rejected", m)
		}
	}
}

func TestApproachSpeed(t *testing.T) {
	// Far out: cruising speed.
	if got := approachSpeed(2.5, 100); got != 2.5 {
		t.Errorf("far from the waypoint = %v, want cruise 2.5", got)
	}
	// 3 m out: eased to distance / steerApproachSeconds.
	if got := approachSpeed(2.5, 3); got != 1.5 {
		t.Errorf("3 m out = %v, want 1.5", got)
	}
	// Never below the floor, and never above a slow cruise.
	if got := approachSpeed(2.5, 0.2); got != steerMinApproachMPS {
		t.Errorf("on top of the waypoint = %v, want the floor", got)
	}
	if got := approachSpeed(0.3, 0.2); got != 0.3 {
		t.Errorf("slow cruise = %v, want 0.3", got)
	}
}

func TestNavHoldsAtLastWaypoint(t *testing.T) {
	// 1 degree of latitude is ~111 km; 1e-5 deg is ~1.1 m.
	const mPerDegLat = 111195.0
	at := navPoint{Lat: 41.0, Lng: -71.0}
	b, calls, stops := drivenBase(t)
	svc := &navService{
		logger: logging.NewTestLogger(t), store: tempStore(t), ms: boat(&at), base: b, speedMPS: 1,
		arrival: arrivalParamsFor(2), hold: true,
	}
	hold := navPoint{Lat: 41.001, Lng: -71.0}
	startRoute(t, svc, navPoint{Lat: 41.0, Lng: -71.0}, hold)

	// First waypoint: advances as usual and drives on toward the last.
	tick(t, svc)
	if g := svc.store.Goal(); g.Index != 1 || g.State != goalActive {
		t.Fatalf("after first waypoint: %+v", g)
	}
	if len(*calls) != 1 || *stops != 0 {
		t.Fatalf("driving to last waypoint: calls=%d stops=%d", len(*calls), *stops)
	}

	// On the last waypoint: the goal stays active on it and the base stops.
	at = hold
	tick(t, svc)
	tick(t, svc)
	g := svc.store.Goal()
	if g.Index != 1 || g.State != goalActive || len(g.remaining()) != 1 {
		t.Fatalf("hold should keep the last waypoint: %+v", g)
	}
	if *stops != 1 || len(*calls) != 1 {
		t.Fatalf("inside hold radius: calls=%d stops=%d, want 1 and 1", len(*calls), *stops)
	}

	// Drift 3 m: past the 2 m radius but inside 2x -> stay stopped.
	at = navPoint{Lat: hold.Lat + 3/mPerDegLat, Lng: hold.Lng}
	tick(t, svc)
	if *stops != 1 || len(*calls) != 1 {
		t.Fatalf("3 m drift: calls=%d stops=%d", len(*calls), *stops)
	}
	// Drift 6 m: drive back.
	at = navPoint{Lat: hold.Lat + 6/mPerDegLat, Lng: hold.Lng}
	tick(t, svc)
	if len(*calls) != 2 {
		t.Fatalf("6 m drift should drive back: calls=%d", len(*calls))
	}
	if g := svc.store.Goal(); g.State != goalActive {
		t.Fatalf("drifting off must not end the hold: %+v", g)
	}
	// Back inside: stop again.
	at = hold
	tick(t, svc)
	if *stops != 2 {
		t.Fatalf("back on the hold point: stops=%d, want 2", *stops)
	}

	// Cancel ends the hold.
	if _, err := svc.Cancel(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if g := svc.store.Goal(); g.State != goalCanceled {
		t.Fatalf("after cancel: %+v", g)
	}
}

func TestNavWithoutHoldFinishesAtLastWaypoint(t *testing.T) {
	at := navPoint{Lat: 41.0, Lng: -71.0}
	svc := testNavService(t)
	svc.ms = boat(&at)
	startRoute(t, svc, at)
	svc.checkArrival(context.Background())
	if g := svc.store.Goal(); g.State != goalSucceeded {
		t.Fatalf("no hold: last waypoint should finish the route: %+v", g)
	}
}

func TestHoldStop(t *testing.T) {
	const r, coast = 2.0, 4.0
	for _, tc := range []struct {
		name          string
		dist, closing float64
		stopped, want bool
	}{
		{"inside radius, still", 1, 0, false, true},
		{"outside radius, still", 3, 0, false, false},
		// 1 m/s × 4 s = 4 m glide: from 5.5 m it ends at 1.5 m, inside.
		{"glide ends inside: cut early", 5.5, 1, false, true},
		{"glide ends outside: keep driving", 7, 1, false, false},
		{"opening: no early cut", 2.5, -1, false, false},
		{"stopped, within resume band", 3.5, 0, true, true},
		{"stopped, drifted past band", 4.5, 0, true, false},
		// Cut early at 9 m, still gliding in at 1.5 m/s: don't restart.
		{"stopped mid-glide outside band", 9, 1.5, true, true},
		{"stopped, drifting away past band", 4.5, -0.3, true, false},
	} {
		if got := holdStop(tc.dist, tc.closing, r, coast, tc.stopped); got != tc.want {
			t.Errorf("%s: holdStop(%v, %v, stopped=%v) = %v, want %v", tc.name, tc.dist, tc.closing, tc.stopped, got, tc.want)
		}
	}
}

func TestNavConfigHoldCoast(t *testing.T) {
	ok := NavConfig{MovementSensor: "gps", Base: "boat", SpeedKnots: 2, Hold: true, HoldCoastS: 3}
	if _, _, err := ok.Validate("nav"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []NavConfig{
		{MovementSensor: "gps", Base: "boat", HoldCoastS: 3},
		{MovementSensor: "gps", Base: "boat", Hold: true, HoldCoastS: -1},
		{MovementSensor: "gps", Base: "boat", Hold: true, HoldCoastS: 600},
	} {
		if _, _, err := bad.Validate("nav"); err == nil {
			t.Errorf("expected error for %+v", bad)
		}
	}
}

func TestNavHoldCutsMotorsBeforeTheGlide(t *testing.T) {
	const mPerDegLat = 111195.0
	hold := navPoint{Lat: 41.0, Lng: -71.0}
	at := navPoint{Lat: hold.Lat - 6/mPerDegLat, Lng: hold.Lng}
	b, calls, stops := drivenBase(t)
	svc := &navService{
		logger: logging.NewTestLogger(t), store: tempStore(t), ms: boat(&at), base: b, speedMPS: 1,
		arrival: arrivalParamsFor(2), hold: true,
	}
	startRoute(t, svc, hold)

	// 6 m out with no speed history: keep driving.
	svc.steer(context.Background())
	if len(*calls) != 1 || *stops != 0 {
		t.Fatalf("first tick: calls=%d stops=%d", len(*calls), *stops)
	}
	// A second ago it was 8 m out: closing at 2 m/s, a 4 s glide covers 8 m,
	// so the motors cut now, well outside the 2 m radius.
	svc.holdPrevDist, svc.holdPrevAt = 8, time.Now().Add(-time.Second)
	svc.steer(context.Background())
	if *stops != 1 || len(*calls) != 1 {
		t.Fatalf("early cut: calls=%d stops=%d", len(*calls), *stops)
	}
}
