package vc

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/golang/geo/r3"
	"github.com/pkg/errors"
)

// Steering: when the nav service has a `base`, a steering loop runs every
// steerInterval. While a goal is active it reads the boat's position and
// compass heading, takes the initial great-circle bearing to the goal's next
// waypoint and the turn from the current heading to that bearing (positive =
// left, as the base API defines it), and commands the base in one of two
// modes:
//
//   - Turn only (no speed_knots): Spin(turn). For a base that holds a heading
//     while something else sets the speed — on the n2k-base (n2k_base.go) a
//     Spin becomes "autopilot, hold current heading - turn", i.e. the bearing.
//     Re-sending every tick doubles as the autopilot's keepalive.
//   - Drive (speed_knots set): SetVelocity(forward, turn rate). For a base that
//     moves the boat itself (thrusters). The turn rate is proportional to the
//     heading error, capped; forward speed falls off as the error grows and is
//     zero when the waypoint is more than 90° off the bow (turn first). It
//     also eases off on the final approach to a waypoint (approachSpeed).
//
// With hold set, the last waypoint stays the goal (nav.go), so the loop keeps
// steering for it. A driven base is stopped inside the arrival radius and
// driven back once the boat drifts holdResumeFactor radii away; an autopilot
// base keeps being pointed at the waypoint.
//
// The motors are cut early, once the boat's predicted glide (closing speed ×
// hold_coast_s) would carry it into the radius, and stay off until that
// glide is spent and the boat sits holdResumeFactor radii out (holdStop).
//
// When the goal stops being active (last waypoint reached, canceled,
// suspended) the base is stopped once. In drive mode the base is also stopped
// when position or heading can't be read, so it never runs blind on a stale
// command; and when the service closes.
//
// Waypoint arrival is still decided by the arrival poller (nav.go); the
// steering loop just reads the goal it leaves behind.

const (
	// steerInterval is how often the steering loop commands the base.
	steerInterval = time.Second
	// steerLogDeltaDeg: a bearing change smaller than this isn't logged.
	steerLogDeltaDeg = 5.0
	// steerLogInterval throttles repeated steering warnings.
	steerLogInterval = 30 * time.Second

	// steerSpinDegsPerSec is the rate passed to Spin. The base API treats 0
	// as "stop", so it must be nonzero; an autopilot picks its own turn rate,
	// and the n2k-base ignores it.
	steerSpinDegsPerSec = 5.0

	// steerTurnGain is the drive-mode turn rate per degree of heading error
	// (deg/s per deg): 10° off -> 5°/s. At 1.0 the loop, which only runs once
	// a second and sits on top of the base's own turn-rate loop, overshot and
	// hunted across the course line on a small, quick-turning boat.
	steerTurnGain = 0.5
	// steerMaxTurnDegsPerSec caps the drive-mode turn rate.
	steerMaxTurnDegsPerSec = 20.0

	// steerApproachSeconds and steerMinApproachMPS slow a driven base as it
	// closes on a waypoint: forward speed is capped at distance /
	// steerApproachSeconds, but never below steerMinApproachMPS. The cap only
	// bites within a few boat-seconds of the waypoint, so a small arrival
	// radius is entered rather than shot through between ticks; with the
	// default 50 m radius the waypoint is reached long before it matters.
	steerApproachSeconds = 2.0
	steerMinApproachMPS  = 0.5

	// holdResumeFactor: while holding at the last waypoint (config hold), a
	// driven base stopped inside the arrival radius starts driving back only
	// once the boat is this many radii away, so GPS jitter at the edge of the
	// radius doesn't toggle the motors every tick.
	holdResumeFactor = 2.0
	// defaultHoldCoastS is the glide time constant when hold_coast_s is
	// unset. Measured on bathy1 (2026-12-13): cut at ~1.3 m/s, it glided
	// about 5-6 m, slowing ~20% a second.
	defaultHoldCoastS = 4.0
	// maxHoldCoastS caps hold_coast_s; longer is a unit mix-up.
	maxHoldCoastS = 60.0
	// holdClosingMaxGap: a closing speed is only computed from two distance
	// readings at most this far apart, so a stale reading (after a pause in
	// steering) can't produce a bogus speed.
	holdClosingMaxGap = 5 * time.Second
	// holdClosingMinGap: readings closer together than this are too short a
	// baseline for a speed (GPS jitter would dominate); the last speed stands.
	holdClosingMinGap = 500 * time.Millisecond

	// metersPerSecPerKnot converts the config's knots to the base API's SI.
	metersPerSecPerKnot = 1852.0 / 3600.0
	// maxSpeedKnots: no boat goes faster (the water speed record is ~276 kn);
	// a bigger speed_knots is a typo or a unit mix-up, not a setting.
	maxSpeedKnots = 200.0
)

// velocityCommand is the drive-mode SetVelocity for a heading error of
// turnDeg (positive = waypoint is to the left) at cruising speed speedMPS:
// forward speed in mm/s (base API linear Y) and turn rate in deg/s (base API
// angular Z, positive = left).
func velocityCommand(turnDeg, speedMPS float64) (linearMmPerSec, angularDegsPerSec float64) {
	angularDegsPerSec = math.Max(-steerMaxTurnDegsPerSec, math.Min(steerMaxTurnDegsPerSec, steerTurnGain*turnDeg))
	if math.Abs(turnDeg) < 90 {
		linearMmPerSec = speedMPS * 1000 * math.Cos(turnDeg*math.Pi/180)
	}
	return linearMmPerSec, angularDegsPerSec
}

// holdStop decides, while holding at the last waypoint, whether a driven
// base should be stopped. dist is metres to the hold point, closingMPS how
// fast that distance is shrinking (negative = opening), coastS the glide time
// constant, and stopped whether the base is already stopped for the hold.
//
// The boat glides about closingMPS×coastS after the motors cut, so it stops
// once that glide would end inside the radius. Once stopped it stays stopped
// while the glide would end within holdResumeFactor radii, so it neither
// restarts mid-glide after an early cut nor toggles on GPS jitter.
func holdStop(dist, closingMPS, radius, coastS float64, stopped bool) bool {
	coast := math.Max(0, closingMPS) * coastS
	if stopped {
		return dist-coast <= holdResumeFactor*radius
	}
	return dist-coast <= radius
}

// holdCoastSeconds is the configured glide time constant, or the default.
func (s *navService) holdCoastSeconds() float64 {
	if s.holdCoastS > 0 {
		return s.holdCoastS
	}
	return defaultHoldCoastS
}

// approachSpeed is the drive-mode forward speed at distanceMeters from the
// next waypoint: the cruising speed, eased off on the final approach.
func approachSpeed(cruiseMPS, distanceMeters float64) float64 {
	limit := math.Max(steerMinApproachMPS, distanceMeters/steerApproachSeconds)
	return math.Min(cruiseMPS, limit)
}

// bearingDegrees is the initial great-circle bearing from a to b, degrees
// true in [0, 360).
func bearingDegrees(aLat, aLng, bLat, bLng float64) float64 {
	toRad := func(d float64) float64 { return d * math.Pi / 180 }
	φ1, φ2 := toRad(aLat), toRad(bLat)
	Δλ := toRad(bLng - aLng)
	y := math.Sin(Δλ) * math.Cos(φ2)
	x := math.Cos(φ1)*math.Sin(φ2) - math.Sin(φ1)*math.Cos(φ2)*math.Cos(Δλ)
	return normalizeDegrees(math.Atan2(y, x) * 180 / math.Pi)
}

func headingDelta(a, b float64) float64 {
	d := math.Abs(normalizeDegrees(a) - normalizeDegrees(b))
	if d > 180 {
		d = 360 - d
	}
	return d
}

// turnDegrees is the Spin angle that turns a boat heading `from` onto `to`
// the short way: in (-180, 180], positive to the left (counter-clockwise), as
// the base API defines Spin.
func turnDegrees(from, to float64) float64 {
	d := normalizeDegrees(from - to)
	if d > 180 {
		d -= 360
	}
	return d
}

// startSteering launches the steering loop.
func (s *navService) startSteering() {
	ctx, cancel := context.WithCancel(context.Background())
	s.steerCancel = cancel
	s.steerDone = make(chan struct{})
	go func() {
		defer close(s.steerDone)
		ticker := time.NewTicker(steerInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.steer(ctx)
			}
		}
	}()
}

// driving reports whether the base is driven with SetVelocity.
func (s *navService) driving() bool { return s.speedMPS > 0 }

// maybeSteerWarn throttles a steering warning to one per steerLogInterval.
// Call with steerMu held.
func (s *navService) maybeSteerWarn(msg string, kvs ...interface{}) {
	now := time.Now()
	if now.Sub(s.lastSteerLog) < steerLogInterval {
		return
	}
	s.lastSteerLog = now
	s.logger.Warnw(msg, kvs...)
}

// stopSteering stops the base if this service was steering it.
func (s *navService) stopSteering(ctx context.Context, reason string) {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	s.stopSteeringLocked(ctx, reason)
}

func (s *navService) stopSteeringLocked(ctx context.Context, reason string) {
	if s.base == nil || s.steerHeading == nil {
		return
	}
	s.steerHeading = nil
	if err := s.base.Stop(ctx, nil); err != nil {
		s.logger.Warnw("steering: base Stop failed", "err", err, "reason", reason)
		return
	}
	s.logger.Infof("steering: stopped (%s)", reason)
}

// steer is one steering tick: point the base at the active goal's next
// waypoint (and, in drive mode, move toward it), or stop it when there's no
// active goal.
func (s *navService) steer(ctx context.Context) {
	if s.base == nil || s.ms == nil {
		return
	}
	g := s.store.Goal()
	if g == nil || g.State != goalActive || len(g.remaining()) == 0 {
		s.stopSteering(ctx, "no active goal")
		return
	}
	wp := g.remaining()[0]
	holding := s.hold && len(g.remaining()) == 1

	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	if !holding {
		s.holdStopped = false
		s.holdPrevAt = time.Time{}
		s.holdClosing = 0
	}

	// lost handles a missing fix: a driven base is stopped rather than left
	// running on its last command; an autopilot keeps its last heading.
	lost := func(msg string, err error) {
		s.maybeSteerWarn("steering: "+msg, "err", err)
		if s.driving() {
			s.stopSteeringLocked(ctx, msg)
		}
	}
	pt, _, err := s.ms.Position(ctx, nil)
	if err != nil || pt == nil || (pt.Lat() == 0 && pt.Lng() == 0) {
		lost("no position fix", err)
		return
	}
	cur, err := s.ms.CompassHeading(ctx, nil)
	if err != nil || math.IsNaN(cur) {
		lost("movement sensor has no compass heading", err)
		return
	}
	h := bearingDegrees(pt.Lat(), pt.Lng(), wp.Lat, wp.Lng)
	turn := turnDegrees(cur, h)

	if s.driving() {
		dist := haversineMeters(pt.Lat(), pt.Lng(), wp.Lat, wp.Lng)
		if holding {
			now := time.Now()
			gap := now.Sub(s.holdPrevAt)
			switch {
			case s.holdPrevAt.IsZero() || gap > holdClosingMaxGap:
				s.holdClosing = 0
				s.holdPrevDist, s.holdPrevAt = dist, now
			case gap >= holdClosingMinGap:
				s.holdClosing = (s.holdPrevDist - dist) / gap.Seconds()
				s.holdPrevDist, s.holdPrevAt = dist, now
			}
			closing := s.holdClosing
			if holdStop(dist, closing, s.arrivalThresholds().ArrivalMeters, s.holdCoastSeconds(), s.holdStopped) {
				if !s.holdStopped {
					s.holdStopped = true
					s.stopSteeringLocked(ctx, fmt.Sprintf("holding at final waypoint, %.1f m off, closing at %.1f m/s", dist, closing))
				}
				return
			}
			if s.holdStopped {
				s.holdStopped = false
				s.logger.Infof("steering: drifted %.1f m off the hold point, driving back", dist)
			}
		}
		lin, ang := velocityCommand(turn, approachSpeed(s.speedMPS, dist))
		err = s.base.SetVelocity(ctx, r3.Vector{Y: lin}, r3.Vector{Z: ang}, nil)
	} else {
		err = s.base.Spin(ctx, turn, steerSpinDegsPerSec, nil)
	}
	if err != nil {
		s.maybeSteerWarn("steering: commanding base failed", "err", err, "bearing", h, "turn", turn)
		if s.driving() {
			s.stopSteeringLocked(ctx, "commanding base failed")
		}
		return
	}
	if s.steerHeading == nil || headingDelta(*s.steerHeading, h) >= steerLogDeltaDeg {
		s.logger.Infof("steering: bearing %.0f° to waypoint %d of %d (heading %.0f°)", h, g.Index+1, len(g.Waypoints), cur)
	}
	s.steerHeading = &h
}

// doSendWaypoints hands the active goal's remaining waypoints to the base,
// with the caller's options (route name, ids, dst) passed through.
func (s *navService) doSendWaypoints(ctx context.Context, raw interface{}) (map[string]interface{}, error) {
	if s.base == nil {
		return nil, errors.New("send_waypoints: nav service has no base configured")
	}
	var wps []navPoint
	if g := s.store.Goal(); g.open() {
		wps = g.remaining()
	}
	if len(wps) == 0 {
		return nil, errors.New("send_waypoints: no waypoints to send (no open goal)")
	}
	payload := map[string]interface{}{}
	if m, ok := raw.(map[string]interface{}); ok {
		for k, v := range m {
			payload[k] = v
		}
	}
	list := make([]interface{}, len(wps))
	for i, p := range wps {
		list[i] = map[string]interface{}{"lat": p.Lat, "lng": p.Lng}
	}
	payload["waypoints"] = list
	return s.base.DoCommand(ctx, map[string]interface{}{"send_waypoints": payload})
}
