package vc

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/erh/viam-chartplotter/mapdata/noaa"
	"github.com/erh/viam-chartplotter/mapdata/places"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"

	"github.com/erh/vmodutils"
	"github.com/viamrobotics/zeroconf"

	"go.mongodb.org/mongo-driver/mongo"
	mongoopts "go.mongodb.org/mongo-driver/mongo/options"

	"github.com/erh/viam-chartplotter/mapdata/osmtiler"
	"github.com/erh/viam-chartplotter/render"
	"github.com/erh/viam-chartplotter/weather"
	"github.com/erh/viam-chartplotter/weather/store"
)

//go:embed dist
var staticFS embed.FS

func DistFS() (fs.FS, error) {
	return fs.Sub(staticFS, "dist")
}

var Model = resource.ModelNamespace("erh").WithFamily("viam-chartplotter").WithModel("chartplotter")

// DefaultHostedTileServer is the public map+weather server the frontend falls
// back to when this instance has no Mongo of its own (mongo_uri unset and no
// explicit tile_server_base_url). It serves the same /noaa-enc/tile and
// /noaa-weather endpoints with permissive CORS.
const DefaultHostedTileServer = "http://nycmaps.checkmatemaps.com/"

// ResolveTileServerBaseURL decides where the frontend fetches tiles+weather:
// an explicit tile_server_base_url wins; otherwise, when this instance has no
// Mongo of its own, fall back to the public hosted server so tiles and weather
// work with zero setup; otherwise "" (same-origin, this instance serves them).
func ResolveTileServerBaseURL(explicit, mongoURI string) string {
	if explicit != "" {
		return explicit
	}
	if mongoURI == "" {
		return DefaultHostedTileServer
	}
	return ""
}

func init() {
	resource.RegisterComponent(
		generic.API,
		Model,
		resource.Registration[resource.Resource, *ChartplotterConfig]{
			Constructor: newServer,
		})
}

// ChartplotterConfig carries the attributes that name other machine
// resources — they feed the LAN display API (/api/*, see displayapi.go
// and TVOS_PLAN.md). All optional; the rest of the chartplotter's knobs
// (port, mongo, caching, …) are read straight off config.Attributes in
// newServer and aren't declared here.
type ChartplotterConfig struct {
	MovementSensor string   `json:"movement_sensor,omitempty"`
	DepthSensor    string   `json:"depth_sensor,omitempty"`
	RouteSensor    string   `json:"route_sensor,omitempty"`
	NavService     string   `json:"nav_service,omitempty"`
	Cameras        []string `json:"cameras,omitempty"`
}

// Validate declares the named resources as optional dependencies: the
// server should come up (tiles + web app) even when a named sensor or
// camera is missing, with just its /api endpoint unavailable.
func (cfg *ChartplotterConfig) Validate(path string) ([]string, []string, error) {
	var opt []string
	for _, n := range []string{cfg.MovementSensor, cfg.DepthSensor, cfg.RouteSensor, cfg.NavService} {
		if n != "" {
			opt = append(opt, n)
		}
	}
	opt = append(opt, cfg.Cameras...)
	return nil, opt, nil
}

func newServer(ctx context.Context, deps resource.Dependencies, config resource.Config, logger logging.Logger) (resource.Resource, error) {
	dist, err := DistFS()
	if err != nil {
		return nil, err
	}
	cfg, err := resource.NativeConfig[*ChartplotterConfig](config)
	if err != nil {
		return nil, err
	}
	api := NewDisplayAPI(deps, cfg, logger.Sublogger("displayApi"))
	api.anchor = startAnchorAlarm(api.anchorGPS, anchorPath(config.ResourceName().Name),
		defaultAnchorDelay, defaultAnchorGPSTimeout, logger.Sublogger("anchor"))
	port := config.Attributes.Int("port", 8888)
	cacheDir := config.Attributes.String("noaa_cache_dir")
	cacheMaxBytes := int64(config.Attributes.Int("noaa_cache_max_bytes", 0))
	// "draft" (feet) drives the depth-shading bands. DEPMS covers
	// 3.3 ft → draft, DEPMD covers draft → 2×draft, DEPDW (safe water,
	// white) is ≥ 2×draft. Fall back to legacy "safe_depth_ft" name so
	// older configs keep working.
	draftFt := config.Attributes.Float64("draft", config.Attributes.Float64("safe_depth_ft", 6))
	// "ideal_depth" (feet) is the auto-router's *preferred* depth: draft is the
	// hard floor it will never cross, ideal_depth is the water it tries to stay
	// in when there's a choice. 0 = twice the draft, matching the chart's own
	// safe-water (DEPDW) band.
	idealDepthFt := config.Attributes.Float64("ideal_depth", 0)
	myBoatIcon := config.Attributes.String("myboat_icon_path")
	// Mongo connection for the OSM tile underlay. Config attribute
	// wins, env var (MONGO_URI) is the dev-friendly fallback so you
	// don't have to wire it into config every time. Same idea for
	// db/coll names; both default to "osm"/"features" when neither
	// config nor env is set.
	mongoURI := firstNonEmpty(config.Attributes.String("mongo_uri"), os.Getenv("MONGO_URI"))
	mongoDB := firstNonEmpty(config.Attributes.String("mongo_db"), os.Getenv("MONGO_DB"), "osm")
	mongoColl := firstNonEmpty(config.Attributes.String("mongo_coll"), os.Getenv("MONGO_COLL"), "features")
	// Base URL of a SEPARATE map+weather (tile) server the frontend should fetch
	// tiles/weather from. An explicit tile_server_base_url is for a split
	// deployment (dedicated cmd/tileserver owns rendering); otherwise, with no
	// Mongo here, fall back to the hosted server; otherwise same-origin. Exposed
	// to the frontend via /app-config.
	tileServerBaseURL := ResolveTileServerBaseURL(config.Attributes.String("tile_server_base_url"), mongoURI)
	// chart_only puts the frontend in chart-extended (kiosk) mode: no robot/boat
	// to connect to, so the app skips the Viam connection and shows only the
	// chart — no boat marker, AIS, navigation, camera, or app panels. Exposed via
	// /app-config; the frontend also auto-enters it when no host is resolvable.
	chartOnly := config.Attributes.Bool("chart_only", false)
	res, err := StartChartplotterServer(config.ResourceName(), dist, logger, port, cacheDir, cacheMaxBytes, draftFt, idealDepthFt, myBoatIcon, mongoURI, mongoDB, mongoColl, tileServerBaseURL, chartOnly,
		config.Attributes.String("estimated_depth_dir"), api)
	if err != nil {
		api.Close()
		return nil, err
	}
	return res, nil
}

// mdnsInstanceName returns the Bonjour instance name for the display
// API: the hostname (sans macOS's ".local" suffix), plus the resource
// name when it isn't the plain default — a machine can run several
// chartplotters (different ports) and mDNS instance names must be
// unique per network. Resource names are unique per machine, so at most
// one can be the default "chartplotter", which keeps the bare hostname
// existing TVs were paired with.
//
// Any remaining dot is replaced: the zeroconf lib encodes the instance
// into the PTR target unescaped, so a dotted instance grows an extra
// DNS label and mDNSResponder-based browsers (macOS, tvOS) silently
// drop the service — verified against a live advertisement; a macOS
// hostname used verbatim is exactly that failure.
func mdnsInstanceName(hostname string, name resource.Name) string {
	host := strings.ReplaceAll(strings.TrimSuffix(hostname, ".local"), ".", "-")
	instance := firstNonEmpty(host, name.ShortName(), "chartplotter")
	if short := name.ShortName(); host != "" && short != "chartplotter" {
		instance = host + " " + short
	}
	return strings.ReplaceAll(instance, ".", "-")
}

// machineUnicastIPs collects this machine's non-loopback unicast
// addresses for the mDNS host records, mirroring what the zeroconf lib
// gathers on its own Register path.
func machineUnicastIPs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				out = append(out, ipnet.IP.String())
			}
		}
	}
	return out
}

// firstNonEmpty returns the first non-empty string in vals, or "".
// Used for the layered "config → env → default" knob resolution.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// resolveCacheRoot picks the parent directory under which both the WMS proxy cache
// (noaa-wms/) and the ENC store (noaa-enc/) live. An explicit path wins; otherwise
// we use the OS user cache dir, falling back to the temp dir if HOME is unset.
func resolveCacheRoot(configured string) string {
	if configured != "" {
		return configured
	}
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "viam-chartplotter")
}

// withCORS adds permissive CORS headers so a chartplotter app served from one
// origin can fetch tiles/weather from a separate map+weather server. The data
// is public, read-only GETs; OPTIONS preflights are answered 204 immediately.
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// appHandler picks the handler the server is built on. withCredentials is
// vmodutils's, which hands every visitor this machine's Viam API key in a
// cookie so the page can connect to the robot. A chart-only server has no
// robot page and may be public, so it serves mux directly and the key never
// reaches a response.
func appHandler(withCredentials http.Handler, mux *http.ServeMux, chartOnly bool) http.Handler {
	if chartOnly {
		return mux
	}
	return withCookiePathRoot(withCredentials)
}

// withCookiePathRoot wraps an http.Handler so any Set-Cookie headers
// it writes that don't already specify a Path get `Path=/` appended.
// Required because vmodutils's cookie middleware doesn't set Path
// and Go's default-Path-from-request-URL behaviour fans out the same
// cookie into a copy per tile path.
func withCookiePathRoot(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&cookiePathRootWriter{ResponseWriter: w}, r)
	})
}

type cookiePathRootWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *cookiePathRootWriter) fixCookies() {
	cookies := w.Header().Values("Set-Cookie")
	if len(cookies) == 0 {
		return
	}
	w.Header().Del("Set-Cookie")
	for _, c := range cookies {
		if !strings.Contains(strings.ToLower(c), "path=") {
			c = c + "; Path=/"
		}
		w.Header().Add("Set-Cookie", c)
	}
}

func (w *cookiePathRootWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.fixCookies()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *cookiePathRootWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// mongoServerSelectionTimeout is how long a query looks for a live server. The
// driver's default of 30 s is spent by every query while the database is down.
const mongoServerSelectionTimeout = 5 * time.Second

// StartChartplotterServer wires the static frontend, the NOAA WMS caching proxy, and
// the ENC catalog/store handlers, and starts an HTTP server on the given port.
// draftFt is the boat's draft in feet — drives the depth-shading bands at
// chart-detail zoom (DEPMS up to draft, DEPMD up to 2×draft, DEPDW above).
// The per-request `?sd=` query param overrides it.
func StartChartplotterServer(
	name resource.Name,
	dist fs.FS,
	logger logging.Logger,
	port int,
	cacheRoot string,
	cacheMaxBytes int64,
	draftFt float64,
	idealDepthFt float64,
	myBoatIconPath string,
	mongoURI string,
	mongoDB string,
	mongoColl string,
	tileServerBaseURL string,
	chartOnly bool,
	estimatedDepthDir string,
	api *DisplayAPI,
) (resource.Resource, error) {
	// Stand up tracing before anything else so even the early-init
	// errors get captured. Shutdown is wired through chartplotterResource
	// so spans buffered in the BatchSpanProcessor flush on module unload.
	tracerShutdown, err := initTracer(logger.Sublogger("tracing"))
	if err != nil {
		logger.Warnf("tracing init failed: %v — continuing without spans", err)
		tracerShutdown = func(context.Context) error { return nil }
	}

	mux, server, err := vmodutils.PrepInModuleServer(dist, logger.Sublogger("accessLog"), nil)
	if err != nil {
		_ = tracerShutdown(context.Background())
		return nil, err
	}
	// vmodutils.PrepInModuleServer installs a cookie middleware that
	// calls http.SetCookie(w, &http.Cookie{Name, Value}) without
	// setting Path — Go then fills in the request URL's directory as
	// the default Path. That means every tile URL gets its own copy of
	// `api-key` / `api-key-id` / `host` cookies, fanning out into
	// hundreds of duplicates per session. Wrap the server handler so
	// any outgoing Set-Cookie gets a global Path=/ if it doesn't
	// already specify one.
	//
	// Chart-only servers skip that middleware; see appHandler.
	server.Handler = appHandler(server.Handler, mux, chartOnly)
	// Tracing + slow-request logging wraps the outermost handler so the
	// span / timing covers cookie middleware too. otelhttp creates a
	// span per request; the slow-log middleware emits a WARN line for
	// anything over CHARTPLOTTER_SLOW_LOG_MS (default 500 ms).
	server.Handler = withTracing(logger.Sublogger("slowReq"), server.Handler)
	// Permissive CORS on the read-only tile/weather/data API so a chartplotter
	// app on one origin (e.g. :8888) can fetch tiles and weather from a
	// separate map+weather server on another (e.g. :8989). Tiles/weather are
	// public GETs, so a blanket allow-origin is fine; preflights are answered
	// 204. Outermost wrapper so OPTIONS short-circuits before anything else.
	server.Handler = withCORS(server.Handler)

	root := resolveCacheRoot(cacheRoot)

	wmsCache, err := NewNoaaCache(filepath.Join(root, "noaa-wms"), cacheMaxBytes, logger.Sublogger("noaaCache"))
	if err != nil {
		return nil, err
	}
	wmsCache.Register(mux)
	logger.Infof("noaa wms cache: %s (max %d bytes, stale after %s)",
		wmsCache.cacheDir, wmsCache.maxBytes, wmsCache.staleAfter)

	// Rendering reads ENC features from MongoDB (datasync keeps it populated);
	// the disk ENC catalog/store + on-demand .000 download pipeline is retired.
	// encDir is now only the parent of the rendered-tile PNG cache.
	encDir := filepath.Join(root, "noaa-enc")
	encRenderer := render.NewENCRenderer(logger.Sublogger("encRender"))
	if estimatedDepthDir != "" {
		// Optional, so a missing or half-copied one doesn't take the charts down.
		if err := encRenderer.SetEstimatedDepthDir(estimatedDepthDir); err != nil {
			logger.Warnf("no estimated depth to show yet: %v", err)
		}
	}
	encTileCache, err := render.NewENCTileCache(filepath.Join(encDir, "tiles"))
	if err != nil {
		return nil, err
	}
	// Age rendered tiles off disk so the cache doesn't grow without bound and
	// stale-version tiles (left after an ENCRenderRulesVersion bump) get
	// reclaimed. 30-day TTL, swept daily; cleans once on start.
	encTileCache.StartCleaner(logger.Sublogger("tileCleaner"), 30*24*time.Hour, 24*time.Hour)
	// The /compare debug endpoint fetches a NOAA WMS tile via the WMS cache.
	// render/ doesn't import the WMS cache (would be an import cycle), so we
	// inject the fetch: build the canonical query here and hit the cache.
	wmsFetch := func(ctx context.Context, z, x, y int, layers string) ([]byte, error) {
		canonical := wmsCanonicalForTile(tileXYZ{x: x, y: y, z: z}, layers)
		b, _, _, err := wmsCache.fetch(ctx, canonical, "image/png")
		return b, err
	}
	encHandlers := render.NewENCHandlers(encRenderer, encTileCache, wmsFetch, draftFt)
	encHandlers.SetDefaultIdealDepthFt(idealDepthFt)
	// OSM underlay layer — render by querying a MongoDB collection
	// populated offline by `osmtools ingest`. The URI is the only
	// required piece; if unset, the /noaa-enc/osm-tile/ endpoint
	// refuses to render (transparent fallback only) and the frontend
	// layer is effectively a no-op.
	// weatherColl is set when Mongo connects below, then wired into the weather
	// cache so it serves forecasts from Mongo (populated by weathersync) before
	// falling back to disk/upstream.
	var weatherColl *mongo.Collection
	mongoChartsOK := false
	if mongoURI != "" {
		mctx, mcancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer mcancel()
		mclient, err := mongo.Connect(mctx, mongoopts.Client().ApplyURI(mongoURI).
			SetServerSelectionTimeout(mongoServerSelectionTimeout))
		if err != nil {
			logger.Warnf("osm underlay disabled: mongo connect: %v", err)
		} else if err := mclient.Ping(mctx, nil); err != nil && tileServerBaseURL != "" {
			logger.Warnf("osm underlay disabled: mongo ping: %v", err)
		} else {
			if err != nil {
				// Nothing to fall back to, so attach it anyway: the driver
				// reconnects by itself, and until then requests say it is down.
				logger.Warnf("mongo is not answering, charts will fail until it does: %v", err)
			}
			// mongoColl is no longer a single collection — features are
			// partitioned across per-minZoom-bucket collections (see
			// osmtiler.OpenOSMCollections). The configured "collection
			// name" is kept in StartChartplotterServer's signature for
			// back-compat with existing module configs, but ignored here;
			// the bucket collections have fixed names within the chosen
			// database.
			_ = mongoColl
			db := mclient.Database(mongoDB)
			colls := osmtiler.OpenOSMCollections(db)
			encRenderer.SetOSMCollections(colls)
			// ENC chart now renders from the noaa feature collection in the
			// same database (populated by `mapsync noaa-ingest`), instead of
			// parsing .000 files off disk at request time.
			encRenderer.SetNOAACollection(noaa.OpenCollection(db))
			// Curated overview-band collection (noaa_lowzoom): valid-simplified
			// geometry makes the z7..z10 query fast. Absent → renderer falls back
			// to the full collection at every zoom.
			encRenderer.SetNOAALowZoomCollection(noaa.OpenLowZoomCollectionIfBuilt(mctx, db))
			// Precomputed navigability tiles for the auto-router. Built on
			// demand and cached here; absent, routing falls back to
			// rasterising the polygons per request.
			navColl := noaa.OpenNavGridCollection(db)
			if err := noaa.EnsureNavGridIndexes(mctx, navColl); err != nil {
				logger.Warnf("navgrid index: %v", err)
			}
			encRenderer.SetNavGridCollection(navColl)
			// The gazetteer backing the search box. Built by
			// `datasync --build-places`; absent, search falls back to regex.
			encRenderer.SetPlacesCollection(places.Open(db))
			weatherColl = store.OpenCollection(db)
			mongoChartsOK = true
			logger.Infof("osm underlay: mongo db=%s buckets=%s/%s/%s; enc=%s; weather=%s",
				mongoDB, osmtiler.CollOverview, osmtiler.CollCoastal, osmtiler.CollDetail, noaa.CollNOAA, store.CollWeather)
		}
	} else {
		logger.Info("osm underlay disabled (set mongo_uri config or MONGO_URI env to enable)")
	}
	// No local chart store: forward the chart endpoints to the one server that
	// has Mongo attached (see render/proxy.go). The app then only ever talks to
	// its own origin, which is what makes the JSON endpoints work from a
	// browser without CORS on the far end.
	if !mongoChartsOK && tileServerBaseURL != "" {
		if p, err := render.NewUpstreamProxy(tileServerBaseURL, logger); err != nil {
			logger.Warnf("chart proxy disabled: %v", err)
		} else {
			encHandlers.SetUpstream(p)
			logger.Infof("chart proxy: no local mongo, forwarding /noaa-enc/* to %s", p.Host())
		}
	}
	encHandlers.Register(mux)
	logger.Infof("noaa enc renderer ready (mongo-backed; tile cache %s, default draft=%.1f ft)", filepath.Join(encDir, "tiles"), draftFt)
	if mongoChartsOK {
		// Slow background prewarm of the US-east-coast overview tiles (all of
		// z7, then z8) into the disk tile cache: at most one tile per second,
		// and only after 30s with no /noaa-enc/* requests — a user panning the
		// map always wins. Already-cached tiles are skipped, so once a sweep
		// has completed (or after restarts) this is just cheap cache probes.
		encHandlers.StartPrewarm([4]float64{-82.0, 24.0, -66.5, 45.5}, []int{7, 8})
		logger.Info("tile prewarm: east-coast z7/z8 background sweep started (idle-only, <=1 tile/s)")
	}

	// NOAA weather serving. The frontend wind layer (ol-wind) consumes
	// /noaa-weather/data/{model}/latest.json. Serve is Mongo-only: a weathersync
	// service populates the weather collection; this server just reads it. No
	// disk prewarm/cleaner here — those belong to the populate side. The disk
	// dir is still passed for NewWeatherCache's raw-ecmwf staging used by any
	// co-located populate path.
	weatherDir := filepath.Join(root, "noaa-weather")
	weatherCache, err := weather.NewWeatherCache(weatherDir, logger.Sublogger("weather"))
	if err != nil {
		logger.Warnf("weather cache disabled: %v", err)
	} else {
		if weatherColl != nil {
			weatherCache.SetWeatherCollection(weatherColl)
			logger.Infof("weather: serving from Mongo collection %q (Mongo-only)", store.CollWeather)
		} else {
			logger.Warnf("weather: no Mongo collection configured — /noaa-weather/data will 503 until a weathersync populates it")
		}
		weatherCache.Register(mux)
		logger.Infof("noaa weather serve ready")
	}

	// Per-process instance ID. The frontend polls /version and reloads when it
	// changes, so the browser picks up a new build/restart without manual refresh.
	instanceID := newInstanceID()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]string{"instance": instanceID})
	})

	// /app-config exposes runtime settings the frontend needs but can't know at
	// build time. tileServerBaseURL tells the app where to fetch map tiles and
	// weather: empty = same-origin (this server), otherwise a separate
	// map+weather server (e.g. http://host:8989) set via tile_server_base_url.
	mux.HandleFunc("/app-config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tileServerBaseURL": tileServerBaseURL,
			"chartOnly":         chartOnly,
		})
	})
	if tileServerBaseURL != "" {
		logger.Infof("tile/weather server base URL: %s (frontend will fetch tiles+weather from here)", tileServerBaseURL)
	}

	// Optional override for the user's-own-boat marker icon. Resolved once at
	// startup; if the file is missing or unreadable we log and fall back to the
	// frontend's bundled default. AIS markers are unaffected.
	if myBoatIconPath != "" {
		abs, err := filepath.Abs(myBoatIconPath)
		if err != nil {
			logger.Warnf("myboat_icon_path %q: %v — falling back to default", myBoatIconPath, err)
		} else if info, err := os.Stat(abs); err != nil || info.IsDir() {
			logger.Warnf("myboat_icon_path %q not a readable file — falling back to default", abs)
		} else {
			mux.HandleFunc("/myboat-icon", func(w http.ResponseWriter, r *http.Request) {
				// Match the file's mtime in the ETag/If-Modified-Since flow that
				// http.ServeFile already implements, but no long-lived cache —
				// the user can swap the file and a reload picks it up.
				w.Header().Set("Cache-Control", "no-cache")
				http.ServeFile(w, r, abs)
			})
			logger.Infof("myboat icon: %s", abs)
		}
	}

	// LAN display API (see displayapi.go / TVOS_PLAN.md) + Bonjour
	// advertisement so thin clients (the tvOS app) can discover this
	// server with zero configuration. Only the module path passes an
	// api — the standalone cmd/run and cmd/tileserver don't.
	var mdnsServer *zeroconf.Server
	if api != nil {
		api.Register(mux)
		hostname, _ := os.Hostname()
		instance := mdnsInstanceName(hostname, name)
		txt := []string{"path=/api"}
		// macOS hostnames already carry a ".local" suffix; fed through
		// zeroconf.Register (which appends the domain to os.Hostname()
		// itself), the advertised host records become a bogus
		// "name.local.local." that mDNSResponder silently discards — the
		// service answers raw multicast queries but never shows up in
		// any Apple browser, the tvOS app included. Register with an
		// explicit stripped host + our own address list instead; plain
		// Register stays as the fallback when either can't be determined.
		host := strings.TrimSuffix(hostname, ".local")
		if ips := machineUnicastIPs(); host != "" && len(ips) > 0 {
			mdnsServer, err = zeroconf.RegisterProxy(
				instance, "_viam-chartplotter._tcp", "local.", port,
				host, ips, txt, nil, logger.Sublogger("mdns").AsZap())
		} else {
			mdnsServer, err = zeroconf.Register(
				instance, "_viam-chartplotter._tcp", "local.", port,
				txt, nil, logger.Sublogger("mdns").AsZap())
		}
		if err != nil {
			logger.Warnf("mdns advertisement failed (display clients need a manual address): %v", err)
			mdnsServer = nil
		} else {
			logger.Infof("mdns: advertising %q as _viam-chartplotter._tcp on port %d", instance, port)
		}
	}

	server.Addr = fmt.Sprintf(":%d", port)
	logger.Infof("going to listen on %v", server.Addr)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Errorf("error ListenAndServe: %v", err)
		}
	}()

	return &chartplotterResource{
		name:           name,
		server:         server,
		weatherCache:   weatherCache,
		tileCache:      encTileCache,
		encHandlers:    encHandlers,
		mdnsServer:     mdnsServer,
		api:            api,
		tracerShutdown: tracerShutdown,
	}, nil
}

type chartplotterResource struct {
	resource.AlwaysRebuild

	name           resource.Name
	server         *http.Server
	weatherCache   *weather.WeatherCache
	tileCache      *render.ENCTileCache
	encHandlers    *render.ENCHandlers
	mdnsServer     *zeroconf.Server
	api            *DisplayAPI
	tracerShutdown func(context.Context) error
}

func (r *chartplotterResource) Name() resource.Name { return r.name }

// Status satisfies the resource.Resource interface (added in rdk). The
// chartplotter has no meaningful per-resource status to report.
func (r *chartplotterResource) Status(ctx context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}

func (r *chartplotterResource) Close(ctx context.Context) error {
	if r.mdnsServer != nil {
		r.mdnsServer.Shutdown()
	}
	if r.api != nil {
		r.api.Close()
	}
	if r.weatherCache != nil {
		r.weatherCache.Close()
	}
	if r.encHandlers != nil {
		r.encHandlers.StopPrewarm()
	}
	if r.tileCache != nil {
		r.tileCache.StopCleaner()
	}
	err := r.server.Close()
	// Flush buffered spans last — the slow-log middleware emits one on
	// every request and the batch processor would otherwise drop the
	// in-flight batch when the process exits.
	if r.tracerShutdown != nil {
		_ = r.tracerShutdown(ctx)
	}
	return err
}

// DoCommand handles the anchor alarm's commands (anchorAlarm.command).
func (r *chartplotterResource) DoCommand(ctx context.Context, cmd map[string]any) (map[string]any, error) {
	if r.api != nil && r.api.anchor != nil {
		if out, ok, err := r.api.anchor.command(cmd); ok {
			return out, err
		}
	}
	return nil, nil
}

func newInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand only fails on a broken OS RNG; fall back to a fixed
		// string so the endpoint still responds (and reload-on-change still
		// works on the next successful start).
		return "fallback"
	}
	return hex.EncodeToString(b[:])
}
