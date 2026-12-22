package vc

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"

	"go.viam.com/rdk/components/movementsensor"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
)

// AnchorAlarmModel is a sensor that watches the boat's position against a
// dropped anchor. The anchor is set from the web app (DoCommand) and its
// `alarm` reading is what a Viam trigger alerts on.
var AnchorAlarmModel = resource.ModelNamespace("erh").WithFamily("viam-chartplotter").WithModel("anchor-alarm")

const (
	defaultAnchorRadiusM = 50.0
	minAnchorRadiusM     = 5.0
	maxAnchorRadiusM     = 2000.0

	defaultAnchorDelay      = 15 * time.Second
	defaultAnchorGPSTimeout = 60 * time.Second

	anchorPollInterval = time.Second
	// anchorPositionTimeout bounds one GPS read, so a hung movement sensor
	// counts as no fix instead of stalling the watch.
	anchorPositionTimeout = 5 * time.Second
)

// Values of the `reason` reading while the alarm is on.
const (
	anchorReasonDragging = "outside_radius"
	anchorReasonNoGPS    = "no_gps"
)

func init() {
	resource.RegisterComponent(
		sensor.API,
		AnchorAlarmModel,
		resource.Registration[sensor.Sensor, *AnchorAlarmConfig]{
			Constructor: newAnchorAlarm,
		})
}

// AnchorAlarmConfig configures the anchor alarm. The anchor position itself
// isn't configuration: it's set from the app and persisted at DataPath
// (default "<user-cache-dir>/viam-chartplotter/anchor/<resource_name>.json").
//
// RadiusM is the radius used when the app doesn't give one. DelayS is how long
// the boat must stay outside the radius before the alarm goes on, and back
// inside before it goes off, so one bad fix doesn't wake anybody. GPSTimeoutS
// is how long the GPS may be missing before that raises the alarm too.
type AnchorAlarmConfig struct {
	MovementSensor string  `json:"movement_sensor"`
	RadiusM        float64 `json:"radius_m,omitempty"`
	DelayS         float64 `json:"delay_s,omitempty"`
	GPSTimeoutS    float64 `json:"gps_timeout_s,omitempty"`
	DataPath       string  `json:"data_path,omitempty"`
}

// Validate declares the movement sensor as an optional dependency: if it is
// down, the alarm must still run so it can report no_gps.
func (cfg *AnchorAlarmConfig) Validate(path string) ([]string, []string, error) {
	if cfg.MovementSensor == "" {
		return nil, nil, errors.Errorf("%s: movement_sensor is required", path)
	}
	if cfg.RadiusM != 0 {
		if err := validateAnchorRadius(cfg.RadiusM); err != nil {
			return nil, nil, errors.Wrap(err, path)
		}
	}
	if !(cfg.DelayS >= 0 && cfg.DelayS <= 600) {
		return nil, nil, errors.Errorf("%s: delay_s must be 0..600 seconds", path)
	}
	if !(cfg.GPSTimeoutS >= 0 && cfg.GPSTimeoutS <= 3600) {
		return nil, nil, errors.Errorf("%s: gps_timeout_s must be 0..3600 seconds", path)
	}
	return nil, []string{cfg.MovementSensor}, nil
}

func validateAnchorRadius(r float64) error {
	if !(r >= minAnchorRadiusM && r <= maxAnchorRadiusM) {
		return errors.Errorf("anchor radius must be %v..%v metres, got %v", minAnchorRadiusM, maxAnchorRadiusM, r)
	}
	return nil
}

// anchorPoint is the dropped anchor as persisted.
type anchorPoint struct {
	Lat     float64   `json:"lat"`
	Lng     float64   `json:"lng"`
	RadiusM float64   `json:"radius_m"`
	SetAt   time.Time `json:"set_at"`
}

// anchorWatch is the alarm logic, free of I/O. The zero anchor (nil) means
// the alarm is not set.
type anchorWatch struct {
	delay      time.Duration
	gpsTimeout time.Duration

	anchor *anchorPoint

	pos          navPoint
	lastFix      time.Time // zero until the first fix
	watchSince   time.Time // when the watch started; the GPS timeout counts from here before any fix
	maxDistanceM float64
	dragging     bool
	// flipSince is when the boat was first seen on the other side of the
	// radius from what dragging says; zero while they agree.
	flipSince time.Time
}

func (w *anchorWatch) distance() float64 {
	return haversineMeters(w.anchor.Lat, w.anchor.Lng, w.pos.Lat, w.pos.Lng)
}

// setAnchor replaces the anchor (nil clears it). An alarm that is already on
// stays on only if the boat is outside the new circle too.
func (w *anchorWatch) setAnchor(a *anchorPoint, now time.Time) {
	moved := w.anchor == nil || a == nil || w.anchor.Lat != a.Lat || w.anchor.Lng != a.Lng
	if w.anchor == nil {
		w.watchSince = now
	}
	w.anchor = a
	w.flipSince = time.Time{}
	if moved {
		w.maxDistanceM = 0
	}
	if a == nil || w.lastFix.IsZero() {
		w.dragging = false
		return
	}
	d := w.distance()
	w.maxDistanceM = math.Max(w.maxDistanceM, d)
	w.dragging = w.dragging && d > a.RadiusM
}

// fix records a GPS position and updates the alarm.
func (w *anchorWatch) fix(lat, lng float64, now time.Time) {
	w.pos = navPoint{Lat: lat, Lng: lng}
	w.lastFix = now
	if w.anchor == nil {
		return
	}
	d := w.distance()
	w.maxDistanceM = math.Max(w.maxDistanceM, d)
	if (d > w.anchor.RadiusM) == w.dragging {
		w.flipSince = time.Time{}
		return
	}
	if w.flipSince.IsZero() {
		w.flipSince = now
	}
	if now.Sub(w.flipSince) >= w.delay {
		w.dragging = !w.dragging
		w.flipSince = time.Time{}
	}
}

// gpsOK reports whether there has been a fix within the GPS timeout.
func (w *anchorWatch) gpsOK(now time.Time) bool {
	return !w.lastFix.IsZero() && now.Sub(w.lastFix) <= w.gpsTimeout
}

// readings is the sensor's output. `armed`, `alarm` and `reason` are always
// there; the rest only while an anchor is set.
func (w *anchorWatch) readings(now time.Time) map[string]interface{} {
	out := map[string]interface{}{"armed": w.anchor != nil, "alarm": false, "reason": ""}
	if w.anchor == nil {
		return out
	}
	since := w.lastFix
	if since.Before(w.watchSince) {
		since = w.watchSince
	}
	switch {
	case w.dragging:
		out["alarm"], out["reason"] = true, anchorReasonDragging
	case now.Sub(since) > w.gpsTimeout:
		out["alarm"], out["reason"] = true, anchorReasonNoGPS
	}
	out["gps_ok"] = w.gpsOK(now)
	out["anchor_latitude"] = w.anchor.Lat
	out["anchor_longitude"] = w.anchor.Lng
	out["radius_m"] = w.anchor.RadiusM
	out["set_at"] = w.anchor.SetAt.UTC().Format(time.RFC3339)
	if !w.lastFix.IsZero() {
		out["distance_m"] = w.distance()
		out["max_distance_m"] = w.maxDistanceM
	}
	return out
}

// currentAnchorAlarm is the machine's anchor alarm, for the display API
// (displayapi.go): a separate resource in the same module process.
var currentAnchorAlarm atomic.Pointer[anchorAlarm]

// anchorAlarm polls the movement sensor and keeps an anchorWatch current.
type anchorAlarm struct {
	resource.AlwaysRebuild

	name          resource.Name
	logger        logging.Logger
	ms            movementsensor.MovementSensor // nil when it isn't available
	path          string
	defaultRadius float64

	mu    sync.Mutex
	watch anchorWatch

	cancel context.CancelFunc
	done   chan struct{}
}

func newAnchorAlarm(
	ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger,
) (sensor.Sensor, error) {
	cfg, err := resource.NativeConfig[*AnchorAlarmConfig](conf)
	if err != nil {
		return nil, err
	}
	a := &anchorAlarm{
		name:          conf.ResourceName(),
		logger:        logger,
		path:          cfg.DataPath,
		defaultRadius: cfg.RadiusM,
		watch:         anchorWatch{delay: defaultAnchorDelay, gpsTimeout: defaultAnchorGPSTimeout},
		done:          make(chan struct{}),
	}
	if a.path == "" {
		a.path = filepath.Join(resolveCacheRoot(""), "anchor", a.name.Name+".json")
	}
	if a.defaultRadius == 0 {
		a.defaultRadius = defaultAnchorRadiusM
	}
	if cfg.DelayS > 0 {
		a.watch.delay = time.Duration(cfg.DelayS * float64(time.Second))
	}
	if cfg.GPSTimeoutS > 0 {
		a.watch.gpsTimeout = time.Duration(cfg.GPSTimeoutS * float64(time.Second))
	}
	if a.ms, err = movementsensor.FromDependencies(deps, cfg.MovementSensor); err != nil {
		logger.Warnf("movement_sensor %q is not available: %v", cfg.MovementSensor, err)
		a.ms = nil
	}
	saved, err := loadAnchor(a.path)
	if err != nil {
		return nil, errors.Wrapf(err, "could not load the saved anchor from %q", a.path)
	}
	if saved != nil {
		a.watch.setAnchor(saved, time.Now())
		logger.Infof("anchor alarm still set at %.5f, %.5f, radius %.0f m", saved.Lat, saved.Lng, saved.RadiusM)
	}

	pollCtx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	go a.poll(pollCtx)
	currentAnchorAlarm.Store(a)
	return a, nil
}

func (a *anchorAlarm) poll(ctx context.Context) {
	defer close(a.done)
	ticker := time.NewTicker(anchorPollInterval)
	defer ticker.Stop()
	alarming := false
	for {
		lat, lng, ok := a.readGPS(ctx)

		a.mu.Lock()
		now := time.Now()
		if ok {
			a.watch.fix(lat, lng, now)
		}
		r := a.watch.readings(now)
		a.mu.Unlock()

		if on := r["alarm"].(bool); on != alarming {
			alarming = on
			if on {
				a.logger.Warnf("anchor alarm ON: %v", r)
			} else {
				a.logger.Infof("anchor alarm off: %v", r)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// readGPS returns the current position, or false if there isn't a usable one.
// 0,0 is what an unlocked GPS commonly reports, so it isn't a fix.
func (a *anchorAlarm) readGPS(ctx context.Context) (float64, float64, bool) {
	if a.ms == nil {
		return 0, 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, anchorPositionTimeout)
	defer cancel()
	p, _, err := a.ms.Position(ctx, nil)
	if err != nil || p == nil || !validLatLng(p.Lat(), p.Lng()) || (p.Lat() == 0 && p.Lng() == 0) {
		return 0, 0, false
	}
	return p.Lat(), p.Lng(), true
}

func validLatLng(lat, lng float64) bool {
	return math.Abs(lat) <= 90 && math.Abs(lng) <= 180
}

func (a *anchorAlarm) Name() resource.Name { return a.name }

func (a *anchorAlarm) Status(ctx context.Context) (map[string]interface{}, error) {
	return a.Readings(ctx, nil)
}

func (a *anchorAlarm) Close(ctx context.Context) error {
	currentAnchorAlarm.CompareAndSwap(a, nil)
	a.cancel()
	<-a.done
	return nil
}

func (a *anchorAlarm) Readings(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.watch.readings(time.Now()), nil
}

// DoCommand is how the app sets the alarm. Every command returns the readings.
//
//	{"set_anchor": {"latitude"?, "longitude"?, "radius_m"?}}  no position: where the boat is now
//	{"set_radius": metres}                                    keeps the anchor where it is
//	{"clear_anchor": true}
func (a *anchorAlarm) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()

	var next *anchorPoint
	if raw, ok := cmd["set_anchor"]; ok {
		args, _ := raw.(map[string]interface{})
		p, err := a.anchorFromArgs(args, now)
		if err != nil {
			return nil, err
		}
		next = p
	} else if raw, ok := cmd["set_radius"]; ok {
		if a.watch.anchor == nil {
			return nil, errors.New("no anchor is set")
		}
		r, ok := raw.(float64)
		if !ok {
			return nil, errors.New("set_radius must be a number of metres")
		}
		p := *a.watch.anchor
		p.RadiusM = r
		next = &p
	} else if _, ok := cmd["clear_anchor"]; !ok {
		return nil, resource.ErrDoUnimplemented
	}

	if next != nil {
		if err := validateAnchorRadius(next.RadiusM); err != nil {
			return nil, err
		}
	}
	if err := saveAnchor(a.path, next); err != nil {
		return nil, errors.Wrap(err, "could not save the anchor")
	}
	a.watch.setAnchor(next, now)
	return a.watch.readings(now), nil
}

// anchorFromArgs builds an anchor from set_anchor's payload. Caller holds a.mu.
func (a *anchorAlarm) anchorFromArgs(args map[string]interface{}, now time.Time) (*anchorPoint, error) {
	p := &anchorPoint{RadiusM: a.defaultRadius, SetAt: now}
	if raw, ok := args["radius_m"]; ok {
		if p.RadiusM, ok = raw.(float64); !ok {
			return nil, errors.New("radius_m must be a number")
		}
	}
	rawLat, hasLat := args["latitude"]
	rawLng, hasLng := args["longitude"]
	if !hasLat && !hasLng {
		if !a.watch.gpsOK(now) {
			return nil, errors.New("no GPS position, so the anchor can't be set at the boat")
		}
		p.Lat, p.Lng = a.watch.pos.Lat, a.watch.pos.Lng
		return p, nil
	}
	lat, latOK := rawLat.(float64)
	lng, lngOK := rawLng.(float64)
	if !latOK || !lngOK || !validLatLng(lat, lng) {
		return nil, errors.New("latitude and longitude must both be valid degrees")
	}
	p.Lat, p.Lng = lat, lng
	return p, nil
}

func loadAnchor(path string) (*anchorPoint, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p anchorPoint
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// saveAnchor persists the anchor, or removes the file when p is nil.
func saveAnchor(path string, p *anchorPoint) error {
	if p == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
