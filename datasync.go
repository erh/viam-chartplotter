package vc

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	mongoopts "go.mongodb.org/mongo-driver/mongo/options"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"

	"github.com/erh/viam-chartplotter/mapdata/noaa"
	"github.com/erh/viam-chartplotter/mapdata/osmingest"
	"github.com/erh/viam-chartplotter/mapdata/osmtiler"
)

// DataSync Viam resource: keeps the `noaa` MongoDB collection current for the
// ENTIRE NOAA ENC catalog (worldwide) by periodically refreshing the catalog
// and syncing+parsing every active cell into Mongo (the same pipeline as
// `mapsync noaa-ingest`, but over all cells). NOAA publishes new cell editions
// weekly; this runs on an interval so a deployed fleet's chart data stays fresh
// without anyone running the CLI. Re-runs are cheap — a cell already at the
// current edition+update in Mongo is skipped without re-downloading or parsing.
//
// It also keeps the OpenStreetMap regions listed in OSMRegions loaded. Those are
// big and change slowly, so each is refreshed monthly, not on every pass.
//
// Model: erh:viam-chartplotter:datasync.
var DataSyncModel = resource.ModelNamespace("erh").WithFamily("viam-chartplotter").WithModel("datasync")

func init() {
	resource.RegisterComponent(
		generic.API,
		DataSyncModel,
		resource.Registration[resource.Resource, *DataSyncConfig]{
			Constructor: newDataSync,
		})
}

// DataSyncConfig configures one datasync instance. The whole NOAA catalog is
// always synced — there is no bbox; coverage is the entire published ENC set.
type DataSyncConfig struct {
	MongoURI string `json:"mongo_uri"`
	MongoDB  string `json:"mongo_db,omitempty"` // default "osm"
	ENCDir   string `json:"enc_dir,omitempty"`  // cell download dir; default OS cache

	MinScale int `json:"min_scale,omitempty"` // 0 = no bound (restrict by chart scale)
	MaxScale int `json:"max_scale,omitempty"` // 0 = no bound
	Parallel int `json:"parallel,omitempty"`  // concurrent cell downloads (default 4)

	// ChartDirs are directories on this machine to search, recursively and after
	// each NOAA pass, for more charts to load. NOAA's own cells take
	// precedence, and otherwise the more detailed chart wins. See
	// noaa.IngestDirs.
	ChartDirs []string `json:"chart_dirs,omitempty"`

	// OSMRegions are the OpenStreetMap regions to keep loaded, by their Geofabrik
	// id ("central-america", "us/florida"). Each is downloaded and loaded when it
	// is first listed and every OSMRefreshDays after. Taking one off the list
	// leaves its data in place.
	OSMRegions     []string `json:"osm_regions,omitempty"`
	OSMRefreshDays int      `json:"osm_refresh_days,omitempty"` // default 30
	OSMDir         string   `json:"osm_dir,omitempty"`          // download dir; default OS cache

	// IntervalHours between sync passes (default 24). Re-runs are cheap — cells
	// whose edition+update already match in Mongo are skipped.
	IntervalHours int `json:"interval_hours,omitempty"`
}

// Validate enforces a usable Mongo URI.
func (c *DataSyncConfig) Validate(path string) ([]string, []string, error) {
	if c.MongoURI == "" {
		return nil, nil, fmt.Errorf("%s: mongo_uri required", path)
	}
	for _, dir := range c.ChartDirs {
		if !filepath.IsAbs(dir) {
			return nil, nil, fmt.Errorf("%s: chart_dirs entry %q must be an absolute path", path, dir)
		}
	}
	for _, r := range c.OSMRegions {
		if strings.TrimSpace(r) == "" {
			return nil, nil, fmt.Errorf("%s: osm_regions has an empty entry", path)
		}
	}
	if c.OSMRefreshDays < 0 {
		return nil, nil, fmt.Errorf("%s: osm_refresh_days can't be negative", path)
	}
	return nil, nil, nil
}

func (c *DataSyncConfig) db() string {
	if c.MongoDB != "" {
		return c.MongoDB
	}
	return "osm"
}

func (c *DataSyncConfig) interval() time.Duration {
	if c.IntervalHours > 0 {
		return time.Duration(c.IntervalHours) * time.Hour
	}
	return 24 * time.Hour
}

func (c *DataSyncConfig) encDir() string {
	if c.ENCDir != "" {
		return c.ENCDir
	}
	return cacheDir("noaa-enc")
}

func (c *DataSyncConfig) osmDir() string {
	if c.OSMDir != "" {
		return c.OSMDir
	}
	return cacheDir("osm-sync")
}

func cacheDir(name string) string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "viam-chartplotter", name)
}

type dataSync struct {
	resource.AlwaysRebuild
	resource.Named

	logger logging.Logger
	cfg    *DataSyncConfig

	client *mongo.Client
	coll   *mongo.Collection
	store  *noaa.Store

	mu       sync.Mutex
	cancel   context.CancelFunc
	lastRun  time.Time
	lastStat noaa.IngestStats
	lastErr  string
	lastDirs noaa.DirStats
	dirsErr  string
	osmStat  map[string]osmingest.RegionStatus
	osmErr   string

	// osmMu keeps a sync_now from loading a region the loop is already loading.
	osmMu sync.Mutex
}

func newDataSync(ctx context.Context, _ resource.Dependencies, conf resource.Config, logger logging.Logger) (resource.Resource, error) {
	cfg, err := resource.NativeConfig[*DataSyncConfig](conf)
	if err != nil {
		return nil, err
	}

	connectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client, err := mongo.Connect(connectCtx, mongoopts.Client().ApplyURI(cfg.MongoURI))
	if err != nil {
		return nil, fmt.Errorf("datasync: mongo connect: %w", err)
	}
	if err := client.Ping(connectCtx, nil); err != nil {
		return nil, fmt.Errorf("datasync: mongo ping: %w", err)
	}
	coll := noaa.OpenCollection(client.Database(cfg.db()))
	if err := noaa.EnsureIndexes(ctx, coll); err != nil {
		return nil, fmt.Errorf("datasync: ensure indexes: %w", err)
	}

	catalog, err := noaa.NewCatalog(cfg.encDir(), logger.Sublogger("catalog"))
	if err != nil {
		return nil, err
	}
	store, err := noaa.NewStore(cfg.encDir(), catalog, logger.Sublogger("store"))
	if err != nil {
		return nil, err
	}

	d := &dataSync{
		Named:  conf.ResourceName().AsNamed(),
		logger: logger,
		cfg:    cfg,
		client: client,
		coll:   coll,
		store:  store,
	}
	loopCtx, loopCancel := context.WithCancel(context.Background())
	d.cancel = loopCancel
	go d.runLoop(loopCtx)
	return d, nil
}

func (d *dataSync) runLoop(ctx context.Context) {
	// First pass immediately so a freshly-configured instance populates Mongo
	// without waiting a full interval.
	wake := time.NewTimer(0)
	defer wake.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake.C:
		}
		d.runOnce(ctx)
		wake.Reset(d.cfg.interval())
	}
}

func (d *dataSync) runOnce(ctx context.Context) {
	d.syncNOAA(ctx)
	// Runs even when the NOAA pass failed, so a boat without internet can still
	// load charts from its own disk.
	if len(d.cfg.ChartDirs) > 0 && ctx.Err() == nil {
		d.syncChartDirs(ctx)
	}
	if len(d.cfg.OSMRegions) > 0 && ctx.Err() == nil {
		d.syncOSM(ctx)
	}
}

func (d *dataSync) syncOSM(ctx context.Context) {
	if !d.osmMu.TryLock() {
		d.logger.Infof("datasync: osm regions are already being synced")
		return
	}
	defer d.osmMu.Unlock()
	sync := &osmingest.RegionSync{
		Colls:   osmtiler.OpenOSMCollections(d.coll.Database()),
		Regions: d.cfg.OSMRegions,
		Dir:     d.cfg.osmDir(),
		Refresh: time.Duration(d.cfg.OSMRefreshDays) * 24 * time.Hour,
		Logf:    func(format string, a ...any) { d.logger.Infof(format, a...) },
		OnStatus: func(st osmingest.RegionStatus) {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.osmStat == nil {
				d.osmStat = map[string]osmingest.RegionStatus{}
			}
			d.osmStat[st.Region] = st
		},
	}
	err := sync.Run(ctx)
	d.mu.Lock()
	d.osmErr = ""
	if err != nil {
		d.osmErr = err.Error()
	}
	d.mu.Unlock()
	if err != nil {
		d.logger.Warnf("datasync: osm regions: %v", err)
		return
	}
	d.logger.Infof("datasync: osm regions are current: %s", strings.Join(d.cfg.OSMRegions, ", "))
}

func (d *dataSync) syncChartDirs(ctx context.Context) {
	low := noaa.OpenLowZoomCollectionIfBuilt(ctx, d.coll.Database())
	stats, err := noaa.IngestDirs(ctx, d.coll, low, d.cfg.ChartDirs,
		func(format string, a ...any) { d.logger.Infof(format, a...) })
	d.mu.Lock()
	d.lastDirs = stats
	d.dirsErr = ""
	if err != nil {
		d.dirsErr = err.Error()
	}
	d.mu.Unlock()
	if err != nil {
		d.logger.Warnf("datasync: chart dirs: %v", err)
		return
	}
	d.logger.Infof("datasync: chart dirs: %d cells, %d features, %d unchanged, %d left to NOAA, %d unsupported files, %d errors",
		stats.Cells, stats.Docs, stats.Unchanged, stats.NOAAWins, len(stats.Unsupported), len(stats.Errors))
}

func (d *dataSync) syncNOAA(ctx context.Context) {
	d.logger.Infof("datasync: syncing entire NOAA ENC catalog (worldwide)")
	stats, err := noaa.IngestAll(ctx, d.coll, d.store,
		d.cfg.MinScale, d.cfg.MaxScale, d.cfg.Parallel,
		func(format string, a ...any) { d.logger.Infof(format, a...) })
	d.mu.Lock()
	d.lastRun = time.Now()
	d.lastStat = stats
	if err != nil {
		d.lastErr = err.Error()
	} else {
		d.lastErr = ""
	}
	d.mu.Unlock()
	if err != nil {
		d.logger.Warnf("datasync: %v", err)
		return
	}
	d.logger.Infof("datasync: done — %d cells, %d features, %d skipped, %d write-errors",
		stats.Cells, stats.Docs, stats.CellsSkipped, stats.WriteErrors)
}

func (d *dataSync) Close(_ context.Context) error {
	d.mu.Lock()
	if d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
	d.mu.Unlock()
	if d.client != nil {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = d.client.Disconnect(dctx)
	}
	return nil
}

// toAnySlice converts to the only list type DoCommand responses can carry.
func toAnySlice(in []string) []interface{} {
	out := make([]interface{}, 0, len(in))
	for _, s := range in {
		out = append(out, s)
	}
	return out
}

// DoCommand: {"command":"status"} reports the last run; {"command":"sync_now"}
// triggers an immediate sync in the background.
func (d *dataSync) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	switch op, _ := cmd["command"].(string); op {
	case "", "status":
		d.mu.Lock()
		defer d.mu.Unlock()
		out := map[string]interface{}{
			"lastRun":      d.lastRun.Format(time.RFC3339),
			"cells":        d.lastStat.Cells,
			"features":     d.lastStat.Docs,
			"cellsSkipped": d.lastStat.CellsSkipped,
			"writeErrors":  d.lastStat.WriteErrors,
			"lastError":    d.lastErr,
		}
		if len(d.cfg.ChartDirs) > 0 {
			out["chartDirs"] = map[string]interface{}{
				"cells":       d.lastDirs.Cells,
				"features":    d.lastDirs.Docs,
				"writeErrors": d.lastDirs.WriteErrors,
				"unchanged":   d.lastDirs.Unchanged,
				"noaaWins":    d.lastDirs.NOAAWins,
				"duplicates":  d.lastDirs.Duplicates,
				"unsupported": toAnySlice(d.lastDirs.Unsupported),
				"errors":      toAnySlice(d.lastDirs.Errors),
				"lastError":   d.dirsErr,
			}
		}
		if len(d.cfg.OSMRegions) > 0 {
			regions := map[string]interface{}{}
			for _, name := range d.cfg.OSMRegions {
				st, ok := d.osmStat[name]
				if !ok {
					regions[name] = map[string]interface{}{"state": "waiting"}
					continue
				}
				r := map[string]interface{}{"state": st.State, "features": st.Features, "error": st.Err}
				if !st.Loaded.IsZero() {
					r["loaded"] = st.Loaded.Format(time.RFC3339)
				}
				regions[name] = r
			}
			out["osmRegions"] = regions
			out["osmError"] = d.osmErr
		}
		return out, nil
	case "sync_now":
		go d.runOnce(context.Background())
		return map[string]interface{}{"triggered": true}, nil
	default:
		return nil, fmt.Errorf("unknown command %q", op)
	}
}
