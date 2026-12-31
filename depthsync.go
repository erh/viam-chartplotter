package vc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	mongoopts "go.mongodb.org/mongo-driver/mongo/options"
	"go.viam.com/rdk/app"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"

	"github.com/erh/viam-chartplotter/mapdata/noaa"
	"github.com/erh/viam-chartplotter/mapdata/satdepth"
)

// DepthSyncModel keeps a directory of estimated depths current for the regions
// and boats it is given: it pulls the boats' soundings from Viam's cloud,
// downloads satellite images, and rebuilds when there are new soundings. A
// chartplotter draws the result with estimated_depth_dir. See
// mapdata/satdepth/README.md.
var DepthSyncModel = resource.ModelNamespace("erh").WithFamily("viam-chartplotter").WithModel("depthsync")

func init() {
	resource.RegisterComponent(
		generic.API,
		DepthSyncModel,
		resource.Registration[resource.Resource, *DepthSyncConfig]{
			Constructor: newDepthSync,
		})
}

// DepthSyncConfig says which areas to map, and which boats' soundings to use.
type DepthSyncConfig struct {
	// Dir holds everything, and needs about 1 GB per 110 km square. The tiles to
	// draw are in its "current" directory.
	Dir     string            `json:"dir"`
	Regions []satdepth.Region `json:"regions"`
	Boats   []DepthSyncBoat   `json:"boats"`

	// MongoURI is a chart database, as filled by datasync, for regions with
	// chart_soundings.
	MongoURI string `json:"mongo_uri,omitempty"`

	// IntervalHours between looks for new soundings (default 168, a week).
	IntervalHours int `json:"interval_hours,omitempty"`

	// ImageRefreshDays is how long to use satellite images before downloading
	// newer ones (default 365).
	ImageRefreshDays int `json:"image_refresh_days,omitempty"`
}

// DepthSyncBoat is a boat that captures position and depth to Viam's cloud.
type DepthSyncBoat struct {
	Name           string  `json:"name"`
	MachineID      string  `json:"machine_id"`
	MovementSensor string  `json:"movement_sensor"`
	DepthSensor    string  `json:"depth_sensor"`
	DepthKey       string  `json:"depth_key,omitempty"`    // default "Depth"
	TransducerM    float64 `json:"transducer_m,omitempty"` // below the waterline
	Since          string  `json:"since,omitempty"`        // YYYY-MM-DD, default 3 years ago

	// A key that can read the boat's data, when this machine's own can't.
	APIKeyID string `json:"api_key_id,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
	OrgID    string `json:"org_id,omitempty"` // default its location's primary organization
}

// Validate reports a config that can't work.
func (c *DepthSyncConfig) Validate(path string) ([]string, []string, error) {
	fail := func(format string, a ...any) ([]string, []string, error) {
		return nil, nil, fmt.Errorf("%s: "+format, append([]any{path}, a...)...)
	}
	if !filepath.IsAbs(c.Dir) {
		return fail("dir must be an absolute path")
	}
	if len(c.Regions) == 0 || len(c.Boats) == 0 {
		return fail("needs at least one entry in regions and in boats")
	}
	for i := range c.Regions {
		if err := c.Regions[i].Validate(); err != nil {
			return fail("%w", err)
		}
		if c.Regions[i].ChartSoundings && c.MongoURI == "" {
			return fail("region %q: chart_soundings needs mongo_uri", c.Regions[i].Name)
		}
	}
	for _, b := range c.Boats {
		switch {
		case b.Name == "" || b.MachineID == "" || b.MovementSensor == "" || b.DepthSensor == "":
			return fail("boat %q needs name, machine_id, movement_sensor and depth_sensor", b.Name)
		case filepath.Base(b.MachineID) != b.MachineID:
			return fail("boat %q: machine_id %q isn't an id", b.Name, b.MachineID)
		case b.TransducerM < 0 || b.TransducerM > 15:
			return fail("boat %q: transducer_m is metres below the waterline, from 0 to 15", b.Name)
		case (b.APIKey == "") != (b.APIKeyID == ""):
			return fail("boat %q needs both api_key_id and api_key, or neither", b.Name)
		}
		if _, err := b.since(time.Now()); err != nil {
			return fail("boat %q: since must be YYYY-MM-DD: %w", b.Name, err)
		}
	}
	return nil, nil, nil
}

func (c *DepthSyncConfig) interval() time.Duration {
	if c.IntervalHours > 0 {
		return time.Duration(c.IntervalHours) * time.Hour
	}
	return 7 * 24 * time.Hour
}

func (c *DepthSyncConfig) imagesFor() time.Duration {
	if c.ImageRefreshDays > 0 {
		return time.Duration(c.ImageRefreshDays) * 24 * time.Hour
	}
	return 365 * 24 * time.Hour
}

func (b *DepthSyncBoat) since(now time.Time) (time.Time, error) {
	if b.Since == "" {
		return now.AddDate(-3, 0, 0), nil
	}
	return time.Parse(time.DateOnly, b.Since)
}

// depthSyncRetry is how soon to look again after something went wrong.
const depthSyncRetry = 6 * time.Hour

type depthSync struct {
	resource.AlwaysRebuild
	resource.Named

	logger  logging.Logger
	cfg     *DepthSyncConfig
	builder *satdepth.Builder

	cancel context.CancelFunc
	done   chan struct{}
	now    chan struct{} // asks for a pass

	mu         sync.Mutex
	doing      string
	lastRun    time.Time
	lastErr    string
	boatErrors map[string]string
}

func newDepthSync(_ context.Context, _ resource.Dependencies, conf resource.Config, logger logging.Logger) (resource.Resource, error) {
	cfg, err := resource.NativeConfig[*DepthSyncConfig](conf)
	if err != nil {
		return nil, err
	}
	d := &depthSync{
		Named:  conf.ResourceName().AsNamed(),
		logger: logger,
		cfg:    cfg,
		builder: &satdepth.Builder{
			Dir: cfg.Dir, Regions: cfg.Regions, Logger: logger.Sublogger("build"), ImagesFor: cfg.imagesFor(),
		},
		done: make(chan struct{}),
		now:  make(chan struct{}, 1),
	}
	for _, b := range cfg.Boats {
		since, err := b.since(time.Now())
		if err != nil {
			return nil, err
		}
		key := b.DepthKey
		if key == "" {
			key = "Depth"
		}
		d.builder.Boats = append(d.builder.Boats, satdepth.Boat{
			Name: b.Name, OrgID: b.OrgID, MachineID: b.MachineID, MovementSensor: b.MovementSensor,
			DepthSensor: b.DepthSensor, DepthKey: key, TransducerM: b.TransducerM, Since: since,
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	go d.runLoop(ctx)
	return d, nil
}

func (d *depthSync) runLoop(ctx context.Context) {
	defer close(d.done)
	for {
		err := d.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d.logger.Warnf("depthsync: %v", err)
		}
		wait := d.cfg.interval()
		d.mu.Lock()
		d.doing, d.lastRun, d.lastErr = "", time.Now(), ""
		if err != nil {
			d.lastErr = err.Error()
		}
		if err != nil || len(d.boatErrors) > 0 {
			wait = min(wait, depthSyncRetry)
		}
		d.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-d.now:
		case <-time.After(wait):
		}
	}
}

func (d *depthSync) setDoing(what string) {
	d.mu.Lock()
	d.doing = what
	d.mu.Unlock()
}

func (d *depthSync) runOnce(ctx context.Context) error {
	var boxes []satdepth.Box
	for i := range d.cfg.Regions {
		if box, ok := d.cfg.Regions[i].Box(); ok {
			boxes = append(boxes, box)
		}
	}
	failed := map[string]string{}
	for i := range d.cfg.Boats {
		name := d.cfg.Boats[i].Name
		d.setDoing("getting soundings from " + name)
		n, err := d.fetchBoat(ctx, i, boxes)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// The days it already has still count.
			d.logger.Warnf("depthsync: %s: %v", name, err)
			failed[name] = err.Error()
			continue
		}
		d.logger.Infof("depthsync: %s: checked %d days", name, n)
	}
	d.mu.Lock()
	d.boatErrors = failed
	d.mu.Unlock()

	if len(failed) == len(d.cfg.Boats) {
		return errors.New("couldn't get soundings from any boat, so left the depths as they are; see boatErrors")
	}
	if name := boatToWaitFor(d.builder, failed); name != "" {
		return fmt.Errorf("left the depths as they are, since there are no soundings from %s yet; see boatErrors", name)
	}
	if d.cfg.MongoURI != "" {
		d.setDoing("getting soundings from charts")
		n, err := d.fetchCharted(ctx)
		if err != nil {
			return fmt.Errorf("left the depths as they are, since the charts' soundings couldn't be read: %w", err)
		}
		d.logger.Infof("depthsync: %d soundings from detailed charts", n)
	}
	d.setDoing("building")
	made, err := d.builder.Build(ctx, time.Now())
	if err != nil {
		return err
	}
	if made {
		d.logger.Infof("depthsync: new depths are ready in %s", d.cfg.Dir)
	} else {
		d.logger.Infof("depthsync: no new soundings")
	}
	return nil
}

func (d *depthSync) fetchCharted(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	client, err := mongo.Connect(ctx, mongoopts.Client().ApplyURI(d.cfg.MongoURI))
	if err != nil {
		return 0, err
	}
	defer func() { _ = client.Disconnect(context.WithoutCancel(ctx)) }()
	return d.builder.FetchCharted(ctx, noaa.OpenCollection(client.Database("osm")))
}

// boatToWaitFor returns a boat that failed before any of its soundings were
// fetched, if there are depths already. New ones without it could be worse.
func boatToWaitFor(b *satdepth.Builder, failed map[string]string) string {
	if b.Report() == nil {
		return ""
	}
	for i := range b.Boats {
		if _, ok := failed[b.Boats[i].Name]; ok && !b.HasSoundings(b.Boats[i].Name) {
			return b.Boats[i].Name
		}
	}
	return ""
}

func (d *depthSync) fetchBoat(ctx context.Context, i int, boxes []satdepth.Box) (int, error) {
	cfg, boat := &d.cfg.Boats[i], &d.builder.Boats[i]
	var client *app.ViamClient
	var err error
	if cfg.APIKey != "" {
		client, err = app.CreateViamClientWithAPIKey(ctx, app.Options{}, cfg.APIKey, cfg.APIKeyID, d.logger)
	} else {
		client, err = app.CreateViamClientFromEnvVars(ctx, nil, d.logger)
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = client.Close() }()
	if boat.OrgID == "" {
		if boat.OrgID, err = machineOrgID(ctx, client.AppClient(), boat.MachineID); err != nil {
			return 0, fmt.Errorf("can't look up its organization; does it need an api_key, or an org_id? %w", err)
		}
	}
	return satdepth.FetchSoundings(ctx, client.DataClient(), boat, boxes, d.builder.SoundingsDir(), time.Now(), d.logger)
}

// machineOrgID returns the primary organization of a machine's location.
func machineOrgID(ctx context.Context, ac *app.AppClient, machineID string) (string, error) {
	robot, err := ac.GetRobot(ctx, machineID)
	if err != nil {
		return "", err
	}
	loc, err := ac.GetLocation(ctx, robot.Location)
	if err != nil {
		return "", err
	}
	id := locationPrimaryOrgID(loc)
	if id == "" {
		return "", errors.New("its location has no primary organization")
	}
	return id, nil
}

func (d *depthSync) Close(context.Context) error {
	d.cancel()
	<-d.done
	return nil
}

// DoCommand: {"command":"status"} says what it is doing, how the last pass went
// and how accurate the depths are; {"command":"sync_now"} starts a pass, or
// another one after the pass that is running.
func (d *depthSync) DoCommand(_ context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	switch op, _ := cmd["command"].(string); op {
	case "", "status":
		d.mu.Lock()
		defer d.mu.Unlock()
		out := map[string]interface{}{"doing": d.doing, "lastError": d.lastErr, "tiles": filepath.Join(d.cfg.Dir, "current")}
		if !d.lastRun.IsZero() {
			out["lastRun"] = d.lastRun.Format(time.RFC3339)
		}
		if len(d.boatErrors) > 0 {
			boats := map[string]interface{}{}
			for name, e := range d.boatErrors {
				boats[name] = e
			}
			out["boatErrors"] = boats
		}
		if report := d.builder.Report(); report != nil {
			raw, err := json.Marshal(report)
			if err != nil {
				return nil, err
			}
			var accuracy map[string]interface{}
			if err := json.Unmarshal(raw, &accuracy); err != nil {
				return nil, err
			}
			out["accuracy"] = accuracy
		}
		return out, nil
	case "sync_now":
		select {
		case d.now <- struct{}{}:
		default: // one is already waiting
		}
		return map[string]interface{}{"triggered": true}, nil
	default:
		return nil, fmt.Errorf("unknown command %q", op)
	}
}
