# Viam Chartplotter

A Viam module for marine navigation: a web chartplotter UI that renders NOAA ENC
vector charts + OpenStreetMap + weather, all read from MongoDB. The module ships
several models — one serves the app, the others keep MongoDB populated.

| model | API | role |
|-------|-----|------|
| [`chartplotter`](#chartplotter) | generic | the web UI + tile/weather server (reads charts + weather from Mongo) |
| [`nav`](#navigation) | navigation | persistent waypoint/route navigation service for the UI; optionally steers a base |
| [`n2k-base`](#n2k-base) | base | steers the boat through an NMEA 2000 autopilot (set a heading, push a route) |
| [`area`](#area) | generic | a region (GeoJSON or center+radius) + color the chartplotter draws as an overlay |
| [`anchor-alarm`](#getting-notified) | sensor | the chartplotter's anchor alarm as readings, for cloud alerts |
| [`datasync`](#datasync) | generic | keeps the `noaa` collection current (whole NOAA ENC catalog) |
| [`weathersync`](#weathersync) | generic | decodes weather forecasts into the `weather` collection |
| [`depthsync`](#depthsync) | generic | estimates depths from satellite images and your boats' soundings |

All models share one MongoDB database (default `osm`). Populate it with
`datasync` (with `osm_regions` for the OSM underlay) + `weathersync`, then
point chartplotter instances at the same Mongo.

---

## chartplotter

`erh:viam-chartplotter:chartplotter` — serves the web UI and renders chart +
weather tiles from MongoDB. With `mongo_uri` set, the server reads `osm_*`,
`noaa`, and `weather` collections and renders on demand (no local chart files).
**Without `mongo_uri`** it still serves the UI but points the frontend at the
public hosted map+weather server, so tiles and weather work with zero setup.

The chart *data* endpoints — auto-routing, route optimisation and search — need
the feature store, so without `mongo_uri` this server proxies them to
`tile_server_base_url` (the hosted server by default) instead of failing;
see `render/proxy.go`. The app therefore always calls its own origin for
`/noaa-enc/*` JSON: it needs no knowledge of where the data lives, and a client
that can only reach the module still routes and searches. Only map tiles are
fetched from the hosted server directly, so they aren't relayed through the
boat's uplink.

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `mongo_uri` | string | — (env `MONGO_URI`) | MongoDB URI holding the ingested chart + weather data. Unset → frontend uses the hosted tile/weather server. |
| `mongo_db` | string | `osm` (env `MONGO_DB`) | database name |
| `port` | int | `8888` | HTTP listen port |
| `draft` | float | `6` | boat draft (ft); drives depth-shading bands and is the auto-router's hard floor (legacy: `safe_depth_ft`) |
| `ideal_depth` | float | `0` (= 2x `draft`) | preferred depth (ft) for auto-routing: among safe routes, prefer the one that stays this deep |
| `noaa_cache_dir` | string | OS cache dir | disk cache root for rendered tiles / WMS / weather staging |
| `noaa_cache_max_bytes` | int | `0` (unbounded) | cap on the WMS proxy cache |
| `myboat_icon_path` | string | — | path to a custom boat icon |
| `tile_server_base_url` | string | "" (same-origin; hosted server if `mongo_uri` unset) | base URL of a separate map+weather server the frontend fetches tiles+weather from, and that chart-data endpoints are proxied to when `mongo_uri` is unset. Empty = this instance serves its own. |
| `chart_only` | bool | `false` | chart-extended (kiosk) mode: no boat/robot to connect to — the frontend skips the Viam connection and shows only the chart (no boat marker, AIS, nav, camera, or panels). Also auto-enabled when no host is resolvable. |
| `estimated_depth_dir` | string | — | directory of satellite-estimated depth tiles, such as [`depthsync`](#depthsync)'s `<dir>/current`, shown where there are only overview charts. Checked for a new build every minute. Needs `mongo_uri` on the same instance. **Not for navigation.** |
| `movement_sensor` | string | — | movement sensor for `/api/state` (position/heading/SOG) and the [anchor alarm](#anchor-alarm) |
| `depth_sensor` | string | — | depth sensor; adds `depth_ft` to `/api/state` |
| `route_sensor` | string | — | N2K route sensor (e.g. viamboat); feeds `/api/route` |
| `nav_service` | string | — | navigation service; adds waypoints to `/api/route` |
| `cameras` | string[] | — | cameras exposed as `/api/camera/{name}.jpg` |

```json
{
  "name": "chartplotter",
  "namespace": "rdk",
  "type": "generic",
  "model": "erh:viam-chartplotter:chartplotter",
  "attributes": {
    "port": 8888,
    "mongo_uri": "mongodb://localhost:27017",
    "draft": 6
  }
}
```

### auto-routing

`GET /noaa-enc/autoroute?startLat=&startLon=&endLat=&endLon=` plans a course
between two points over the charted ENC data and returns a waypoint list.
It rasterises DEPARE depths, land, and obstructions in a corridor around the
rhumb line and A*s across it.

Two depths drive it. **`sd`** (feet, defaults to `draft`) is the hard
constraint — the route never crosses water charted shoaler than it.
**`ideal`** (feet, defaults to `ideal_depth`, else 2x draft) is the soft one:
among the routes that are safe, prefer the one that stays that deep, so the
track sits in the channel rather than shaving its edge.

| param | default | description |
|-------|---------|-------------|
| `sd` | `draft` | safe depth (ft) — hard limit |
| `ideal` | `ideal_depth` | preferred depth (ft) |
| `clearance` | `30` | no-go buffer off land/shoals (m); dropped automatically, with a warning, if no route exists with it |
| `soft_clearance` | `150` | band that merely costs more, which centres the route in a channel (m) |
| `pad` | 40% of the direct distance, min 1 nm | how far off the rhumb line the search may wander (m) |
| `max_cell` | `120` | coarsest grid cell (m) the router will plan on; the leg length limit falls out of this |
| `avoid` | — | comma list of area classes to steer around; currently `restricted` (RESARE). Soft — crossed only when there is no alternative |
| `channel_markers` | off | follow the charted channel markers — prefer the water they gate over merely the deepest safe water |
| `max_waypoints` | `80` | cap on the returned route |

**`channel_markers`** routes between the buoys. The depth model knows where the
water is deep; it does not know where the channel is. The marks do — they carry
the dredging, the tide, the shifting bar and the traffic that a DEPARE polygon
compiled years ago does not. With the option on, a port-hand and a starboard-hand
mark that are each other's nearest opposite-handed neighbour (BOYLAT/BCNLAT via
CATLAM, within 800 m, with no charted land between) are read as a *gate*: the
water you pass between. A safe-water mark (BOYSAW/BCNSAW) is a mid-channel gate
on its own. Gate midpoints are linked to their nearest neighbours to recover the
channel's centreline, and being beside that channel rather than in it costs more.

It is a preference, not a constraint, and a local one: it prices only the water
within ~250 m of a channel the marks actually gate, so an offshore passage is
unaffected. A mark with no partner is ignored — on its own a lateral mark says
which side to pass it, which without a heading is not a channel. It can never
open water the depth model closed or close water it left open. If there was
nothing charted to follow, the result says so in `warnings`.

**How long a leg can be** is bounded by resolution, not distance. The grid
covers the whole corridor in a fixed number of cells, so cell size grows with
the leg — roughly 44 m at 10 nm, 87 m at 20 nm, 218 m at 50 nm, 872 m at
200 nm. Past ~120 m a cell is wider than the channel it is supposed to
represent, so the request is refused with the cell size it would have needed.
That works out to about 28 nm at the default corridor pad; raise `max_cell`
(or narrow `pad`) for a longer open-water passage where that precision isn't
needed.

The response carries `waypoints`, distances, `min_depth_meters` (null when
none of the route was charted), `crossed_unknown`, whether either endpoint had
to be snapped to navigable water, and any `warnings`. Water no DEPARE charts
is passable but penalised, so a survey gap doesn't fail the plan — it flags it.
Soundings are not consulted (the feature store drops their Z coordinate);
DEPARE's DRVAL1, the shoalest depth charted for an area, is what it routes on.

In the web app this is the **Auto route…** form in the Routes panel: pick a
start and destination, plan, review the cautions, then load it into nav or
save it as a route.

**Import GPX…** in the same panel adds routes from a GPX file. It lists the
routes, tracks and loose waypoints it finds and draws them on the map; pick
which to keep, and they're saved like any other route. Tracks are thinned to at
most 500 waypoints.

### precomputed navigability tiles

Routing reads "how deep is it here, can I go there" over a wide area. Answering
that from polygons meant fetching and rasterising the same water on every
request — measured at **31,052 documents and 58.6 MB** for one 147x80 km
corridor, to produce a grid that is half a megabyte. The `noaa_navgrid`
collection stores the grid instead.

A tile is a 256x256 cell raster over a slippy-map tile: `int16` decimetres of
charted depth plus a flag byte (land, obstruction, dredged, unsurveyed,
restricted), both zlib-compressed. **~2.4 KB per tile** in practice, since a
tile is mostly runs of the same value.

Tiles are **boat-independent on purpose**. They hold charted depth and physical
facts, never a decision that depends on draft — a wreck with a sounding folds
into the depth rather than becoming a blanket obstruction, so a deep-draft boat
and a dinghy read the same tile and reach different, correct conclusions. The
router applies its own safe depth, clearances and penalties to what it reads.

Tiles are built on demand and cached: the first route through a piece of water
pays for it, everything after reads it. Measured end to end:

| route | cold (builds tiles) | warm (reads them) |
|---|---|---|
| 11 nm coastal | 12.6 s | **0.22 s** |
| 258 nm, 6 legs | 17.3 s | **0.11 s** |

Identical routes both ways. To avoid paying the cold cost in front of a user,
prewarm a region: `./chartdiag --mongo … prewarm --start 41.3,-71.6 --end
41.6,-71.1` builds every zoom of the ladder (z9 ≈ 234 m cells through z13 ≈
15 m) for that box — Narragansett Bay is 220 tiles and 0.5 MB.

`NavGridVersion` is part of each document id, so changing what a tile means
rebuilds rather than silently trusting stale data, and a rollback still finds
its own tiles. With no tiles built (or a gap in coverage) routing falls back to
rasterising the polygons, which is correct and slow.

One thing worth knowing if you touch this: tiles are Web-Mercator, so their
rows are **not** evenly spaced in latitude. The router's grid is
equirectangular, so tiles are *sampled* into it per cell rather than stitched
together — stitching and then reading row index as linear latitude misplaced
the chart by 2.6 km (eleven cells) over a three-degree grid.

### optimizing an existing route

`POST /noaa-enc/optimize` re-plans a waypoint list you already have:

```jsonc
{ "waypoints": [{"lat":41.47,"lng":-71.33}, ...],
  "safe_depth_ft": 6, "ideal_depth_ft": 20,
  "follow_channel_markers": false, // the /autoroute `channel_markers` option
  "keep_waypoints": true }        // the default
```

Every leg is re-planned around land, shoals and obstructions on **one grid over
one chart query** — a ten-waypoint route would otherwise be nine overlapping
fetches of the same water.

`keep_waypoints` (default true) keeps every point you placed and re-plans only
the water between them. A waypoint is usually there for a reason the chart
doesn't record — a stop, a tide gate, something someone saw — so dropping one
isn't a decision to make on your behalf without asking. Set it false to let the
smoother straighten through them and remove the redundant ones.

**Long routes are split into sections.** A 250 nm passage can't be planned on
one grid — its corridor would need cells wider than the channels they
represent. Consecutive legs are greedily grouped into the fewest runs that each
resolve at or below `max_cell`, sharing a chart query wherever they're close
enough to fit one, and the sections are planned concurrently (4 at a time).
A 124 nm, 6-leg route plans in ~14 s; in series it was 40 s. The result reports
`sections`, and `cell_size_meters` is the **coarsest** any section used — the
route is only as well resolved as its worst-resolved part.

A single leg too long to resolve can't be split further, so the error names it:
`leg 2 of 6 is 243.9 nm, which needs 1330 m grid cells (limit 120 m): split it
with an intermediate waypoint…`. An unroutable leg names itself the same way.

The response is otherwise the same shape as `/autoroute`, except
`direct_meters` is the **original route's** length, so you can see what the
optimisation cost or saved.

In the web app it's **Optimize current** beside the Auto route button.

### chart search

`GET /noaa-enc/search?q=<text>[&lat=&lon=][&class=<S-57 acronym>][&limit=<n>]`
finds named features anywhere in the ingested ENC store — lights, wrecks,
canyons, channels, anchorages, harbour facilities. Matching is
case-insensitive substring over the stored `name` (OBJNAM), which is the only
free text the ENC carries; everything else about a feature is codes, so this
is name search, not full-text search over the chart.

Search runs against the **`places` gazetteer**: one collection holding
everything named, drawn from both the ENC and OSM, with a `$text` index over
the names.

It exists because name search over the source collections doesn't scale. An
unanchored regex there is an index scan whose cost tracks the index size rather
than the number of matches — measured at 0.4 s for a common word and 15 s for a
rare one over 274M documents, with the *same query* varying 30x on cache warmth
alone. A text index is inverted, so cost tracks the matches. Measured on the
built region: **0.04-0.2 s**, reliably.

| query | before | now |
|---|---|---|
| `chandler's wharf` | nothing (timed out) | Chandler's Wharf, 0.07 s |
| `marina` near Boothbay | marinas in Boston and Detroit | Boothbay Harbor Marina, 0 nm |

Building it:

```
./datasync --mongo … --build-places --places-bbox=-71.8,40.9,-66.8,44.6
```

Every write is an idempotent upsert keyed on the place's identity, so a build
can be interrupted, resumed, or scoped to a region and extended later — build
the water you sail in first. New England is ~564k places, 103 MB of data and
59 MB of index, and took ~14 minutes. Omit `--places-bbox` for everything.

The identity key rounds position to ~100 m, so the same light charted in the
coastal, approach and harbour cells collapses to one row rather than three.

Two details that matter for matching:

- A quoted phrase in `$text` is **required**, not preferred, so the exact
  phrase is tried as its own query first and the loose terms only if it finds
  nothing. Combining them in one query is phrase-mandatory and returns nothing
  when the name is spelled even slightly differently.
- Ranking puts names carrying **every** word the operator typed above merely
  near ones, comparing on letters only — the data says "Chandler's Wharf", a
  searcher types "chandlers wharf", and treating that as a mismatch buries the
  exact answer under everything sharing the word "wharf".

Results are tagged `source: "chart"` or `"osm"`, because the two answer
different questions: the ENC names lights, wrecks and channels; OSM names
marinas, fuel docks, boatyards and towns. With `lat`/`lon` the results are
ranked nearest-first among equally good name matches.

Where the gazetteer hasn't been built, search falls back to the old regex path
over the source collections — correct, but slow and unreliable for rare names.

In the web app it's the magnifier at the top of the map toolbar: type three or
more characters, and picking a result centres a point feature or frames an
area one.

### anchor alarm

The chartplotter watches the boat against a dropped anchor; there is nothing
else to install unless you want [cloud alerts](#getting-notified). Set it from the web app (anchor button in the left toolbar) or
the mobile app (More menu): drop the anchor at the boat or at a point on the
chart, change the radius, and turn it off. The Apple TV app shows it but can't
change it. The watch runs on the boat, so it carries on with the app closed and
survives restarts.

It uses `movement_sensor`, or the GPS the web app last picked when that isn't
set. The alarm goes on when the boat has been outside the radius for 15 s, or
when there has been no GPS position for 60 s. The radius is measured to the GPS
antenna, so allow for the rode let out plus the distance from the bow to the
antenna.

| DoCommand | effect |
|-----------|--------|
| `{"anchor_status": true}` | nothing; just returns the status |
| `{"set_anchor": {"latitude": 41.17, "longitude": -71.58, "radius_m": 45}}` | sets the anchor; all fields are optional, and without a position it goes where the boat is |
| `{"set_radius": 60}` | changes the radius, in metres (5-2000) |
| `{"clear_anchor": true}` | turns the alarm off |

Each returns the status: `armed`, `alarm` and `reason` (`outside_radius` or
`no_gps`) always, and while armed also `gps_ok`, `anchor_latitude`,
`anchor_longitude`, `radius_m`, `set_at`, `distance_m` and `max_distance_m`.

#### getting notified

Viam triggers fire on data that has synced to the cloud, so the machine needs:

1. The data management service, with capture and sync on.
2. An `anchor-alarm` sensor, with its `Readings` captured. It has no attributes;
   it only reports the chartplotter's status in a form triggers can use (they
   reject captured `DoCommand` data):

```json
{
  "name": "anchor-alarm",
  "api": "rdk:component:sensor",
  "model": "erh:viam-chartplotter:anchor-alarm",
  "service_configs": [
    {
      "type": "data_manager",
      "attributes": {
        "capture_methods": [
          { "method": "Readings", "capture_frequency_hz": 0.1, "additional_params": {} }
        ]
      }
    }
  ]
}
```

3. Two triggers. The second matters: a boat that is offline can't report that it
   is dragging.

```json
"triggers": [
  {
    "name": "anchor-alarm-alert",
    "event": {
      "type": "conditional_data_ingested",
      "conditional": {
        "data_capture_method": "sensor:anchor-alarm:Readings",
        "condition": {
          "evals": [{ "operator": "eq", "value": { "alarm": true } }]
        }
      }
    },
    "notifications": [
      { "type": "email", "value": "all_machine_owners", "seconds_between_notifications": 300 },
      { "type": "push", "value": "all_machine_owners", "application": "com.viam.viammobile", "seconds_between_notifications": 300 }
    ]
  },
  {
    "name": "boat-offline-alert",
    "event": { "type": "part_offline" },
    "notifications": [
      { "type": "email", "value": "all_machine_owners", "seconds_between_notifications": 300 },
      { "type": "push", "value": "all_machine_owners", "application": "com.viam.viammobile", "seconds_between_notifications": 300 }
    ]
  }
]
```

The key is `alarm`, not `readings.alarm`, which never matches. Pushes go to the
Viam mobile app. There is no built-in text message: to text people, add a
`webhook` that calls a service that sends SMS, such as a Twilio function.

### display API (LAN thin clients)

When any of `movement_sensor` / `depth_sensor` / `route_sensor` /
`nav_service` / `cameras` are set, the server exposes a small
unauthenticated JSON/JPEG API for display clients on the boat LAN
(e.g. the tvOS app — see TVOS_PLAN.md), and advertises itself over
mDNS/Bonjour as `_viam-chartplotter._tcp` so clients can discover it
with zero configuration. All names are optional dependencies: the
server still comes up if one is missing; that endpoint answers 503.

The attributes are also optional in practice: whenever the web app
connects it reports the resources it discovered for itself to the nav
service (`set_display_resources` DoCommand), and the display API falls
back to those picks for anything the config doesn't name — explicit
config always wins, field by field. Picks persist across module
restarts, so opening the web app once against a machine is enough to
light up the display API for good.

| endpoint | returns |
|----------|---------|
| `GET /api/info` | which endpoints are configured + camera names |
| `GET /api/state` | `{lat, lng, sog_kn, heading_deg, cog_deg, depth_ft, ts}` |
| `GET /api/route` | `{destination_lat/lng, distance_to_waypoint_m, closing_velocity_m_s, waypoints[], nav_state, nav_route_name, nav_distance_remaining_m}` — `waypoints` are the nav goal's remaining waypoints (`id` = index in the goal's route) |
| `GET /api/anchor` | the [anchor alarm](#anchor-alarm)'s status |
| `GET /api/track` | own-boat track `{points: [{lat, lng, ts}]}`, oldest first — sampled every 10 s in memory (24 h kept), seeded on start with captured position history from the Viam data API when the machine has cloud credentials |
| `GET /api/camera/{name}.jpg` | latest still frame from the named camera |

---

## navigation

`erh:viam-chartplotter:nav` — a `rdk:service:navigation` service (the
locations / routes / goals API, rdk ≥ v1.13) for a GPS map. It keeps track of
**where the boat is going**: the active route, saved locations and saved
routes. Optionally it also **steers** a base toward the next waypoint — either
just turning it (for an autopilot) or driving it along the route at a set
speed (for thrusters).

What each attribute turns on:

| you configure | you get |
|---------------|---------|
| nothing | routes, goals and saved locations through the API; the goal only moves when a client calls the API |
| `movement_sensor` | **auto-arrival**: the goal advances by itself as the boat reaches each waypoint (including rounding a mark without entering the arrival radius, and rejoining a route mid-way) |
| `movement_sensor` + `base` | auto-arrival **and turning**: every second the service turns the base toward the next waypoint (`Spin`). Something else — an autopilot's throttle, the skipper — sets the speed. |
| `movement_sensor` + `base` + `speed_knots` | auto-arrival **and driving**: every second the service drives the base toward the next waypoint at that speed (`SetVelocity`), and stops it at the end of the route |

### attributes

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `movement_sensor` | string | — | movement sensor giving the boat's position (becomes a dependency). Needed for auto-arrival and steering. |
| `data_path` | string | OS cache dir | file that persists saved locations and the latest goal across restarts (an old waypoint-list file is migrated to a route goal) |
| `base` | string | — | base to steer (becomes a dependency): an [`n2k-base`](#n2k-base) autopilot, or a base that drives the boat itself, like thrusters. Requires `movement_sensor`. |
| `arrival_radius_m` | float | `50` | how close (metres, min 1) the boat must get to a waypoint for it to count as reached. 50 m suits a cruising boat; a small boat that should actually reach the point wants a couple of metres. The other arrival thresholds scale with it, and below 25 m the check runs every second instead of every five. |
| `speed_knots` | float | — (turn only) | cruising speed in **knots**, up to 200 (anything faster is rejected as a typo). Set it when the base moves the boat itself: the service then drives the base along the route at this speed. Leave it out for an autopilot. Requires `base`. |
| `hold` | bool | `false` | stay at the last waypoint instead of finishing the route there. The goal stays active on that waypoint: with `speed_knots` the motors are cut once the boat's predicted glide would carry it inside `arrival_radius_m`, and it is driven back once the glide is spent and it sits more than twice that far out; an autopilot keeps being pointed at it. Cancel the goal to end the hold. |
| `hold_coast_s` | float | `4` | how long the boat keeps gliding after the motors cut, as a time constant (glide ≈ closing speed × this). Raise it if the boat overshoots the hold point, lower it if it stops short. Requires `hold`. |

Tracking only:

```json
{
  "name": "nav",
  "namespace": "rdk",
  "type": "navigation",
  "model": "erh:viam-chartplotter:nav",
  "attributes": { "movement_sensor": "gps" }
}
```

Steering an autopilot — nav sets the heading, the autopilot's throttle sets
the speed (see [n2k-base](#n2k-base) for the full setup):

```json
{
  "name": "nav",
  "namespace": "rdk",
  "type": "navigation",
  "model": "erh:viam-chartplotter:nav",
  "attributes": { "movement_sensor": "gps", "base": "autopilot" }
}
```

Driving a thruster base along the route at 2 knots:

```json
{
  "name": "nav",
  "namespace": "rdk",
  "type": "navigation",
  "model": "erh:viam-chartplotter:nav",
  "attributes": { "movement_sensor": "gps", "base": "boat", "speed_knots": 2 }
}
```

### using it

- **Active route** — `NavigateRoute` with a saved route (by name or id) or
  inline waypoints; `GetNavigationStatus` reports the goal (state, the route's
  waypoints and current index, distance remaining). Clients edit the active
  route by re-sending it with `start_index` at the current index, so reached
  waypoints stay on record. `Cancel` clears it; `Suspend`/`Resume` pause it.
- **Single targets** — `NavigateToPoint` / `NavigateToLocation` / `GoToPoint` /
  `GoToLocation` / `ExecutePlan` set a one-point goal. Plans are straight lines.
- **Saved locations** — `AddLocation` (defaults to the boat's position) and the
  rest of the location CRUD, persisted with the goal.
- **Saved routes** — the route RPCs read and write the same location-metadata
  routes as the web Routes panel (inherited parent-location routes are
  read-only). Routes are addressed by id or name. The fields the API's `Route`
  has no slot for travel in `extra` (`notes`, `color`, `source` on `AddRoute`;
  `notes`, `color` on `UpdateRoute`) and come back through the
  `routes_meta` DoCommand below.
- Zones and costmaps are not supported.

### steering

With a `base` configured, while a goal is **active**, the service steers every
second:

1. It reads the boat's position and compass heading from `movement_sensor`.
2. It computes the bearing to the next waypoint, and the turn from the current
   heading to that bearing — the short way round, positive = left, as the base
   API counts it. (Moving on to the next waypoint is the job of auto-arrival,
   which checks every 5 s.)
3. It commands the base, in one of two modes:

| mode | when | each second the service calls | use it for |
|------|------|-------------------------------|------------|
| **turn** | no `speed_knots` | `Spin(turn)` | a base that holds a heading while something else sets the speed — an [`n2k-base`](#n2k-base) autopilot. Re-sending every second keeps the autopilot's input fresh. |
| **drive** | `speed_knots` set | `SetVelocity(forward, turn rate)` | a base that moves the boat itself, like port/starboard thrusters |

In **drive** mode:

- **Turn rate** is 0.5°/s for every degree the bow is off the bearing, capped at
  20°/s. So 10° off → turn at 5°/s.
- **Forward speed** is `speed_knots` when on course, and drops as the bow swings
  off (× cos of the error: 30° off → 87 %, 60° off → 50 %). With the waypoint
  more than 90° off the bow the boat turns without moving forward.
- **The base is stopped** if the position or compass heading can't be read, if
  a command fails, when the route ends, and when the service shuts down — it
  never keeps running on a stale command. It starts again on the next good
  reading.

In both modes:

- When the goal stops being active — the last waypoint is reached, or it is
  canceled or suspended — the service calls the base's `Stop` once. So to start
  steering, start a route or goal (from the web Routes panel or
  `NavigateRoute`); to stop, cancel or suspend it.
- The `movement_sensor` must report a compass heading; without one the
  service tracks the route but doesn't steer.
- The boat heads straight for the next waypoint from wherever it is now, so
  after being set off the line it goes directly for the mark rather than back
  onto the original track.
- Only the standard base API is used (`Spin`, `SetVelocity`, `Stop`), so any
  base that implements it can be steered.

### DoCommands

| command | what it does |
|---------|--------------|
| `{"arrival_status": true}` | snapshot of auto-arrival: boat position, current waypoint, distances, and whether auto-arrival and steering are enabled. Use it to see why a waypoint didn't advance. |
| `{"routes_meta": true}` | the saved-route fields `Route` can't carry: `{routes: [{id, name, notes?, color?, source, createdAt, updatedAt, stats, scope}]}`, in `ListRoutes` order |
| `{"send_waypoints": true}` | hand the active goal's remaining waypoints to the base (needs `base`). On an `n2k-base` this puts the route on the NMEA 2000 bus for other plotters. Optional fields: `{"route_name", "database_id", "route_id", "dst"}`. Alias: `send_waypoints_n2k`. |
| `{"set_display_resources": {...}}` | used by the web app to record which sensors/cameras it picked, for the LAN display API |

---

## n2k-base

`erh:viam-chartplotter:n2k-base` — a `rdk:component:base` that steers the boat
through an **NMEA 2000 autopilot**, using the standard base API: `Spin(angle)`
means "turn this many degrees from where the boat is pointing now", so the base
reads the boat's current heading from its `movement_sensor` and tells the
autopilot to hold the new heading. The autopilot does the turning. The base can
also put a route on the NMEA 2000 bus so another chartplotter (e.g. a Garmin)
can show it.

Example: the boat is heading 010°. `Spin(30)` (30° left) → the autopilot is told
to hold 340°. `Spin(-90)` (90° right) → 100°.

It doesn't talk to the CAN bus itself. It sends each message through a
**sender**: a generic component whose DoCommand accepts
`{"pgn", "priority", "dst", "fields"}` with canboat field names, such as
`viam-labs:viamboat:sender`.

### how the pieces connect

```
nav service ──Spin(turn)──▶ n2k-base ──PGN 127237──▶ sender ──▶ NMEA 2000 bus ──▶ autopilot
  (movement_sensor: gps)     (movement_sensor: gps,
                              sender: n2k-sender)
```

A full setup has three resources — the sender, this base, and the nav service
pointing at it. Give the base and nav the **same** movement sensor: nav works
out the turn from that sensor's heading and the base turns it back into a
heading from the same reading, so the autopilot is told the bearing to the
waypoint exactly.

```json
{
  "components": [
    {
      "name": "n2k-sender",
      "api": "rdk:component:generic",
      "model": "viam-labs:viamboat:sender",
      "attributes": {}
    },
    {
      "name": "autopilot",
      "api": "rdk:component:base",
      "model": "erh:viam-chartplotter:n2k-base",
      "attributes": { "sender": "n2k-sender", "movement_sensor": "gps" }
    }
  ],
  "services": [
    {
      "name": "nav",
      "api": "rdk:service:navigation",
      "model": "erh:viam-chartplotter:nav",
      "attributes": { "movement_sensor": "gps", "base": "autopilot" }
    }
  ]
}
```

(Configure the sender and `gps` per their own modules' docs.)

### attributes

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `sender` | string | **required** | name of the generic sender component (becomes a dependency) |
| `movement_sensor` | string | **required** | movement sensor whose compass heading `Spin` turns from (becomes a dependency). Use one that reports **true** heading: the autopilot is told the result as a true heading. |
| `dst` | int (0–255) | broadcast | NMEA 2000 source address of the autopilot. Set it to send commands to the autopilot only; leave it out to send them to every device. |

### what the base API methods do

| method | behaviour |
|--------|-----------|
| `Spin(angle, degsPerSec)` | tell the autopilot to hold current heading − `angle` (positive = left). Sends PGN 127237 Heading/Track Control with `Steering Mode` "Heading Control", `Heading Reference` "True" and `Heading-To-Steer (Course)`. Returns once the command is sent; the autopilot makes the turn and keeps holding the heading. `degsPerSec` is ignored — the autopilot picks its own turn rate — except that `0` means `Stop`, as for any base. |
| `Stop` | forgets the heading and sends **nothing** to the bus: the autopilot keeps holding the last heading it was given. Taking the autopilot out of auto (standby) is left to the person at the helm. |
| `IsMoving` | true while a heading is set (between `Spin` and `Stop`) |
| `MoveStraight`, `SetPower`, `SetVelocity` | return an error — an autopilot is steered by heading, not by distance, power or speed |
| `GetProperties`, `GetGeometries` | empty |

### DoCommand

Route transfer has no base API method, so it is a DoCommand:

| command | what it does |
|---------|--------------|
| `{"send_waypoints": {"waypoints": [{"lat": 41.16, "lng": -71.58}, ...]}}` | put a route on the bus: one PGN 130066 (Route/WP-List Attributes) then PGN 130067 (Route – WP Name & Position) messages, split to fit fast-packets; up to 252 waypoints, named `WP001`, `WP002`, …. Optional: `route_name` (default "Chartplotter"), `database_id`, `route_id` (default 1), `dst` (default the base's `dst`). The nav service's `send_waypoints` fills in `waypoints` from the active route for you. |

### before you rely on it

- The autopilot must be **engaged** (in auto / heading-hold) for heading
  commands to have any effect; the base doesn't engage it.
- PGN 127237 support varies between autopilot makers. Some only accept heading
  commands through PGN 126208 or their own proprietary messages. Test a small
  `Spin` (e.g. 10° from an SDK script), tied up or in open water, before
  letting the nav service steer.

---

## area

`erh:viam-chartplotter:area` — a generic component that describes a geographic
region to draw on the chart. Define the region either with **GeoJSON** (a
Geometry, Feature, or FeatureCollection) or with a **center + radius**, and give
it a display **color**. The chartplotter discovers every `area` component on the
machine and draws them as a single **"areas"** overlay, shown by default; the
map's layers panel has an **areas** toggle to hide them.

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `geojson` | object | — | a GeoJSON Geometry, Feature, or FeatureCollection outlining the region |
| `center` | [float, float] | — | `[lat, lng]` of a circular region's center (with `radius_nm`) |
| `radius_nm` | float | — | radius (nautical miles) of the circular region |
| `bearing_min` / `bearing_max` | float | — | optional compass sector (degrees, clockwise from north); draws a pie slice from min→max instead of a full circle |
| `color` | string | `#ff3b30` | CSS color for the outline; drawn with a translucent fill |
| `start_date` | string | — | inclusive start month-day `MM-DD` (no year/time); hidden before this day |
| `end_date` | string | — | inclusive end month-day `MM-DD` (no year/time); hidden after this day |

Supply `geojson`, or `center` + `radius_nm`, or both (at least one is required).
Discovery works by probing each generic component with a `{"get_area": true}`
DoCommand, so no naming convention is needed.

`bearing_min` / `bearing_max` (set both, or neither) cut the circle down to a
compass wedge — degrees clockwise from true north, drawn from `bearing_min`
around to `bearing_max`. `bearing_min > bearing_max` wraps through north (e.g.
`315`→`45` is the northern sector). Handy for "150 nm south of here" without
hand-writing a polygon.

`start_date` / `end_date` optionally limit *when* the area is drawn as recurring
`MM-DD` month-days (no year), so the window repeats every year. Either can be set
alone for an open-ended range, and a range may wrap across the year end (e.g.
start `12-01`, end `02-01`). The chartplotter compares them against the local
date and only shows the area on days inside the (inclusive) window, so seasonal
regions appear and disappear on their own.

```json
{
  "name": "restricted-zone",
  "namespace": "rdk",
  "type": "generic",
  "model": "erh:viam-chartplotter:area",
  "attributes": {
    "center": [40.69, -74.04],
    "radius_nm": 0.5,
    "color": "#ff3b30"
  }
}
```

A compass wedge — 150 nm south (SE→S→SW) of a point, shown July 10–19:

```json
{
  "name": "montauk-canyons",
  "namespace": "rdk",
  "type": "generic",
  "model": "erh:viam-chartplotter:area",
  "attributes": {
    "center": [40.694, -72.048],
    "radius_nm": 150,
    "bearing_min": 135,
    "bearing_max": 225,
    "color": "#3b82f6",
    "start_date": "07-10",
    "end_date": "07-19"
  }
}
```

An explicit GeoJSON polygon, shown each summer:

```json
{
  "name": "survey-box",
  "namespace": "rdk",
  "type": "generic",
  "model": "erh:viam-chartplotter:area",
  "attributes": {
    "color": "#3b82f6",
    "start_date": "06-01",
    "end_date": "09-01",
    "geojson": {
      "type": "Polygon",
      "coordinates": [[[-74.05,40.68],[-74.02,40.68],[-74.02,40.70],[-74.05,40.70],[-74.05,40.68]]]
    }
  }
}
```

---

## datasync

`erh:viam-chartplotter:datasync` — periodically refreshes the NOAA ENC catalog
and ingests **every published cell worldwide** into the `noaa` collection. Runs
once on start, then every `interval_hours`; cells already at the current edition
are skipped, so re-runs are cheap. Run on one machine in a fleet.

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `mongo_uri` | string | **required** | MongoDB URI to populate |
| `mongo_db` | string | `osm` | database name |
| `enc_dir` | string | OS cache dir | ENC download/staging directory |
| `min_scale` / `max_scale` | int | `0` (no bound) | restrict ingest by chart compilation scale |
| `parallel` | int | `4` | concurrent cell downloads |
| `interval_hours` | int | `24` | sync interval |
| `chart_dirs` | list of strings | none | absolute paths of directories to search for more charts; see below |
| `osm_regions` | list of strings | none | OpenStreetMap regions to keep loaded; see below |
| `osm_refresh_days` | int | `30` | how often each OpenStreetMap region is downloaded again |
| `osm_dir` | string | OS cache dir | OpenStreetMap download directory |

```json
{
  "name": "datasync",
  "namespace": "rdk",
  "type": "generic",
  "model": "erh:viam-chartplotter:datasync",
  "attributes": { "mongo_uri": "mongodb://localhost:27017", "interval_hours": 24 }
}
```

### Your own charts (`chart_dirs`)

After every NOAA pass, each directory in `chart_dirs` is searched, including its
subdirectories, for charts, which are loaded into the same `noaa` collection:

- S-57: `.000` files plus the numbered updates (`.001`, …) beside them.
- MapMedia vector charts: `.dbv` files. Only the most detailed level is used, and
  the auto-router ignores them: the one real file seen so far is a world overview
  whose shallowest depth area is 0–200 m. See [how the format works](mapdata/dbv/README.md).

```json
"attributes": {
  "mongo_uri": "mongodb://localhost:27017",
  "chart_dirs": ["/home/me/maps", "/mnt/usb/enc"]
}
```

- **NOAA wins.** A chart that NOAA publishes itself is never replaced by a local
  copy, and NOAA wins over a local chart of the same scale.
- **Otherwise the more detailed chart wins**, by compilation scale. A local
  1:50,000 chart is drawn over a NOAA 1:1,200,000 overview, for example. The
  auto-router ranks depths the same way, so it will route on local S-57 charts.
- If two directories hold the same chart, the directory listed first is used.
- Unchanged files are skipped. Deleting a file does not remove its chart from the
  database, so an unplugged disk can't blank the map.
- `min_scale` and `max_scale` don't apply to these files.
- Other formats (`.kap`, `.mbtiles`, encrypted S-63, …) can't be read.
  `{"command": "status"}` lists the ones it recognises, and any errors, under
  `chartDirs`.

Everything in the database is visible to anyone who can reach the chart server,
so check that a chart's license allows that before adding it. The standalone
`datasync` command takes the same list as repeated `--chart-dir` flags.

### OpenStreetMap regions (`osm_regions`)

Land, roads, buildings and place names come from OpenStreetMap. List the regions
to have, and each is downloaded from [Geofabrik](https://download.geofabrik.de)
and loaded, then refreshed every `osm_refresh_days`:

```json
"attributes": {
  "mongo_uri": "mongodb://localhost:27017",
  "osm_regions": ["central-america", "us/florida", "us/puerto-rico", "bermuda"]
}
```

- Use the region's id in [Geofabrik's list](https://download.geofabrik.de/index-v1-nogeom.json).
  US states are `us/<state>`. The names of regions loaded earlier with
  `make ingest-osm-*`, such as `us-florida` or `canada-ontario`, work too, and
  listing one keeps that same data up to date.
- `central-america` includes the whole Caribbean. The small islands, such as the
  British Virgin Islands and Antigua, have no extract of their own.
- Regions may overlap. Each feature is drawn once, from the copy loaded last, but
  every copy takes up disk space.
- A refresh also removes what is gone from OpenStreetMap. Taking a region off the
  list leaves its data in the database.
- Regions load one at a time, after the charts. In the database a region is about
  six times the size of its download. Loading holds the region's coordinates in
  memory, which can be several times the size of the download.
- `{"command": "status"}` shows each region's state under `osmRegions`.

The standalone `datasync` command takes the same list as repeated `--osm-region`
flags; `--osm-only` brings them up to date and exits. `mapsync ingest` still
loads `.osm.pbf` files you already have.

---

## weathersync

`erh:viam-chartplotter:weathersync` — decodes weather forecasts (GFS wind/wave,
isobars, …) from GRIB and writes the served JSON/GeoJSON to the `weather`
collection every `interval_hours`. Chartplotter/tile servers then serve weather
from Mongo instead of each re-fetching GRIB.

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `mongo_uri` | string | **required** | MongoDB URI to populate |
| `mongo_db` | string | `osm` | database name |
| `cache_dir` | string | OS cache dir | GRIB decode/staging directory (auto-cleaned) |
| `models` | []string | all enabled | restrict to specific model names, e.g. `["gfs","ecmwf"]` |
| `max_fh` | int | per-model max | cap the forecast hour synced |
| `interval_hours` | int | `6` | sync interval |

```json
{
  "name": "weathersync",
  "namespace": "rdk",
  "type": "generic",
  "model": "erh:viam-chartplotter:weathersync",
  "attributes": { "mongo_uri": "mongodb://localhost:27017", "interval_hours": 6 }
}
```

---

## depthsync

`erh:viam-chartplotter:depthsync` — estimates shallow-water depth from Sentinel-2
images and your own boats' soundings, for places where NOAA only has overview
charts. Once on start, then every `interval_hours`, it pulls new soundings from
Viam's cloud and, if there are any, rebuilds the depth tiles. New tiles replace
the old ones only if they pass an accuracy check. The shoreline, docks and
breakwaters come from OpenStreetMap. **It's an estimate, not a
survey, and not for navigation**: see [how it works and what it can't
see](mapdata/satdepth/README.md).

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `dir` | string | **required** | absolute path of a directory for everything it makes. Not a RAM disk: allow about 1 GB for each 110 km square |
| `regions` | list | **required** | areas to map, below |
| `boats` | list | **required** | boats whose soundings to use, below |
| `mongo_uri` | string | — | a chart database filled by `datasync`, needed for `chart_soundings` |
| `interval_hours` | int | `168` (a week) | how often to look for new soundings; after a failure it tries again within 6 hours |
| `image_refresh_days` | int | `365` | how long to use satellite images before downloading newer ones, from this year and last |

Each of `regions`:

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `name` | string | **required** | `bahamas` is known, and includes Turks and Caicos; any other name needs a `bbox` |
| `bbox` | [number] | — | `[west, south, east, north]` in degrees, north of the equator |
| `chart_soundings` | bool | `false` | also calibrate with soundings from charts of 1:25,000 or finer in the region and up to 0.25° around it, for where the boats mostly sounded deep water |

Each of `boats`:

| attribute | type | default | description |
|-----------|------|---------|-------------|
| `name` | string | **required** | for the logs |
| `machine_id` | string | **required** | the machine that captures the data below to Viam's cloud |
| `movement_sensor` | string | **required** | its movement sensor, with `Position` captured |
| `depth_sensor` | string | **required** | its depth sensor, with `Readings` captured |
| `depth_key` | string | `Depth` | the reading with the depth below the transducer, in metres |
| `transducer_m` | number | `0` | how far the transducer is below the waterline, in metres. Left out, depths come out too shallow by that much |
| `since` | string | 3 years ago | the first day to look at, `YYYY-MM-DD` |
| `api_key_id`, `api_key` | string | this machine's own | a key that can read the boat's data, needed when it's in another organization |
| `org_id` | string | its location's primary organization | the organization to ask for the data. If its location is shared and queries time out, try another one it's shared with |

```json
{
  "name": "depthsync",
  "namespace": "rdk",
  "type": "generic",
  "model": "erh:viam-chartplotter:depthsync",
  "attributes": {
    "dir": "/var/lib/viam-chartplotter/depth",
    "mongo_uri": "mongodb://localhost:27017",
    "regions": [
      { "name": "bahamas" },
      { "name": "bvi", "bbox": [-65.1, 18.25, -64.2, 18.82], "chart_soundings": true }
    ],
    "boats": [
      {
        "name": "my-boat",
        "machine_id": "00000000-0000-0000-0000-000000000000",
        "movement_sensor": "gps",
        "depth_sensor": "depth",
        "transducer_m": 1.52,
        "api_key_id": "...",
        "api_key": "..."
      }
    ]
  }
}
```

To show the result, set `"estimated_depth_dir": "/var/lib/viam-chartplotter/depth/current"`
on a chartplotter on the same machine. It picks up new builds by itself.

- It needs `python3` with `venv` (`python3-venv` on Debian and Ubuntu), and
  installs what else it needs in `dir`. One region's first build downloads its
  images, and takes about 3 hours for the Bahamas on a 24-core machine with
  128 GB of memory. Allow about 36 GB of memory for that. Later ones reuse them until
  `image_refresh_days` is up.
- A region needs a boat to have been there: at least 500 spots in clear water
  under about 10 m, in one 110 km square.
- Everyone who can see the chart can see the measured depths, and so where the
  boats have been.
- `{"command": "status"}` reports what it's doing, errors for each boat, and how
  accurate the current depths are. `{"command": "sync_now"}` runs it now.

---

## Building

- `make module` — build the Viam module (`bin/viamchartplottermodule`).
- `make run` — run the server locally (`cmd/run`), serving the bundled `dist`.
- `make dev` — the local test loop: the Go server on :8888 **and** the Vite dev
  server on :5173 with hot reload, in one foreground process (Ctrl+C stops
  both). Vite proxies `/noaa-enc`, `/noaa-weather`, `/app-config` and friends to
  :8888, so the dev app behaves like the bundled one. Point it at chart data
  with `make dev MONGO_URI=mongodb://localhost:27017` — without it the frontend
  falls back to the hosted tile server and `/noaa-enc/autoroute` returns 503.
  The Routes panel needs a live navigation service, so open
  `http://localhost:5173/?host=<machine>.viam.cloud&api-key=<key>&authEntity=<key-id>`
  to exercise it; with no params the app comes up chart-only.
- `make ingest-osm-eastcoast` / `make ingest-osm-all` / `make ingest-noaa` —
  populate MongoDB directly (alternative to the sync models for one-off loads).
- `make chartdiag` — build the query/prewarm tool. When a chart query is slow or
  times out, this says why: which indexes exist, the exact filter the server
  runs, its `explain()` plan (index or COLLSCAN, keys and docs examined), and a
  timed live run with the payload size.
  ```
  ./chartdiag --mongo mongodb://host:27017 route --start 41.47,-71.33 --end 41.55,-71.39
  ./chartdiag --mongo mongodb://host:27017 search --q brenton
  ./chartdiag --mongo mongodb://host:27017 osm --q marina
  ./chartdiag --mongo mongodb://host:27017 prewarm --start 41.3,-71.6 --end 41.6,-71.1
  ```
- `make ensure-indexes` — create/refresh the `noaa` collection's indexes
  without re-ingesting (`datasync --indexes-only`). **Run this after pulling a
  change that adds an index** — `name_search` (chart search) and `class_geo`
  (auto-router) are both new. Seconds, against data that's already there; a
  missing index is the usual cause of a `context deadline exceeded` from
  Mongo.
- `make updaterdk` — bump the Viam RDK dependency.

### Overview-tile speed (optional backfills)

Low-zoom tiles cover a huge area, so their `$geoIntersects` walks a large
2dsphere index over full-resolution coastlines/depth areas. Curated low-zoom
collections with pre-simplified geometry make them fast; build them once (re-run
after a sync to refresh):

- `make backfill-noaa-lowzoom` — builds `noaa_lowzoom` (the z7..z10 overview
  band, valid-simplified geometry). Cuts the overview NOAA query ~3-4×. The
  renderer falls back to the full `noaa` collection when it's absent, so this is
  purely a speed-up.
- `make backfill-geomlow` / `make backfill-lowzoom` — the OSM equivalents for the
  `osm_lowzoom` band.

Tests: `go test ./...`. The renderer has a golden-image regression test
(`go test ./render -run TestGoldenTiles`, requires a populated Mongo).
