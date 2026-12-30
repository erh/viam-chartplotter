<script lang="ts">
  import { getCookie, setCookie } from "typescript-cookie";
  import { isNightAt } from "./lib/sun";
  // import '@viamrobotics/prime-core/prime.css';
  import { onMount, onDestroy } from "svelte";
  // The two status icons, drawn inline below. Importing prime-core's Icon
  // component goes through its barrel file, which drags the ag-grid table's
  // stylesheets (200 kB of CSS) and every other component into the bundle.
  import { mdiBroadcast, mdiBroadcastOff } from "@mdi/js";

  import { Logger } from "tslog";
  import type { BoatInfo, PositionPoint } from "./lib/BoatInfo";

  import { Coordinate } from "tsgeo/Coordinate";
  import { DecimalMinutes } from "tsgeo/Formatter/Coordinate/DecimalMinutes";

  import { BSON } from "bsonfy";

  import { LinkedChart } from "svelte-tiny-linked-charts";

  import * as VIAM from "@viamrobotics/sdk";

  import { tankSort } from "./helpers.ts";
  import {
    formatRateDuration,
    pushLevelSample,
    tankRateReport,
    type LevelSample,
  } from "./lib/fuelRate";
  import MarineMap from "./marineMap.svelte";
  import RoutesPanel from "./lib/RoutesPanel.svelte";
  import BaseControl from "./lib/BaseControl.svelte";
  import AnchorPanel from "./lib/AnchorPanel.svelte";
  import { anchorAlarmText, parseAnchorReadings, type AnchorStatus } from "./lib/anchorAlarm";
  import {
    bucketExprs,
    bucketMinutesFor,
    loadTuningFromParams,
    mergeGaugeRows,
    formatRange,
    fromLocalInput,
    rangeFromParams,
    runPool,
    timeChunks,
    toLocalInput,
    validateRange,
    writeRangeParams,
    type HistoryRange,
  } from "./lib/historyRange";
  import {
    activeRouteFromGoal,
    latLngWaypoint,
    routeUpdate,
    withAppended,
    withInserted,
    withMoved,
    withRemoved,
    type ActiveRoute,
    type LatLng,
  } from "./lib/navRoute";
  import YachtDetails from "./YachtDetails.svelte";

  const globalLogger = new Logger({ name: "global" });
  let globalClient: VIAM.RobotClient;
  let globalClientLastReset = new Date();
  let globalClientCloudMetaData = null;

  let globalCloudClient: VIAM.ViamClient;
  // Fragment id -> its config (or null if it couldn't be fetched), so the
  // once-a-second cloud loop doesn't re-request unchanged fragments.
  const fragmentConfigCache = new Map<string, any>();

  // Last status of the chartplotter's anchor alarm; null until one arrives
  // and whenever it can't be read.
  let anchorStatus = $state<AnchorStatus | null>(null);

  // Saved-route preview polylines pushed to the map by RoutesPanel (display-only,
  // not the active nav route). Empty = nothing previewed; may hold many when
  // "show all on map" is on.
  let routePreview = $state<{ waypoints: { lat: number; lng: number }[]; color?: string }[]>([]);

  // Cache of cloud clients for remote parts, keyed by the remote's name
  // (the prefix segment that components from that remote carry, e.g.
  // "myremote" in "myremote:seatemp"). Lazily created on first query
  // for a remote-borne component. Cached for the lifetime of the page
  // so we don't spin a new client on every poll.
  let remoteCloudClients: Record<string, Promise<VIAM.ViamClient>> = {};

  // Track timeout IDs and blob URLs for cleanup
  let updateLoopTimeout: number | undefined;
  let cloudLoopTimeout: number | undefined;
  let versionLoopTimeout: number | undefined;
  let cameraBlobUrls: Record<string, string> = {};
  // Camera name -> start time (ms) of its outstanding getImages request.
  const cameraInFlight: Record<string, number> = {};
  const CAMERA_REQUEST_STALE_MS = 15 * 1000;

  // Server instance ID seen on first successful /version fetch. When the
  // module restarts (e.g. after an upgrade) the ID changes and we reload
  // so the browser picks up the new build without a manual refresh.
  let serverInstanceID: string | null = null;

  // Consecutive /version failures before we ever got an instance ID. With no
  // chartplotter module behind the page (`vite dev`, or the app served by
  // something else) /version never answers, and polling it every 10 s just
  // fills the console with the browser's own "GET /version 500" lines, which
  // a catch can't silence. So give up after a few misses; once an ID has been
  // seen, keep polling through restarts as before.
  let versionMisses = 0;
  const VERSION_MAX_MISSES = 3;

  async function checkServerVersion() {
    try {
      const resp = await fetch("/version", { cache: "no-store" });
      if (!resp.ok && serverInstanceID === null && ++versionMisses >= VERSION_MAX_MISSES) {
        console.log("no /version endpoint (HTTP " + resp.status + "); not polling it");
        return;
      }
      if (resp.ok) {
        const data = await resp.json();
        const id = data?.instance;
        if (typeof id === "string" && id !== "") {
          if (serverInstanceID === null) {
            serverInstanceID = id;
          } else if (id !== serverInstanceID) {
            window.location.reload();
            return;
          }
        }
      }
    } catch {
      // Server unreachable (mid-restart). Try again on the next tick, unless
      // it has never answered at all.
      if (serverInstanceID === null && ++versionMisses >= VERSION_MAX_MISSES) return;
    }
    versionLoopTimeout = setTimeout(checkServerVersion, 10000);
  }

  let globalData = $state({
    pos: new Coordinate(0, 0),
    posHistory: [],
    posHistoryLastCheck: 0,
    posString: "n/a",
    speed: 0.0,
    temp: 0.0,
    depth: 0.0,
    showDepthOnTrack: false,
    heading: 0.0,
    cog: null as number | null,
    windSpeed: 0.0,
    windAngle: 0.0,
    spotZeroFW: 0.0,
    spotZeroSW: 0.0,
    seakeeperData: {
      power_available: 0,
      power_enabled: 0,
      stabilize_available: false,
      stabilize_enabled: false,
      progress_bar_percentage: 0.0,
    },
    gauges: {},
    acPowers: {},
    vicPowers: {},
    vicDoors: {},
    acPowerData: false,
    gaugesToHistorical: {},
    // Water-temperature history (15-min buckets, last 24h). Same shape
    // as gaugesToHistorical entries: { ts: <fetched-at>, data: [{_id,
    // ts, temp}] }. Filled by updateSeaTempHistory; rendered as a
    // sparkline next to the live Water Temp readout when populated.
    seaTempHistorical: null as { ts: Date; data: any[] } | null,

    allResources: [],
    machineStatus: {
      resources: [],
    },

    cameraNames: [],
    lastCameraTimes: [],

    navWaypoints: [] as { id: string; lat: number; lng: number }[],
    // The open goal's state ("active"/"suspended", null when none) and the
    // service's distance to go along it, in metres (active goals only).
    navState: null as "active" | "suspended" | null,
    navDistanceRemainingM: null as number | null,

    // Regions loaded from `area` components on the machine (see
    // discoverAreas). Each carries a normalized GeoJSON FeatureCollection and
    // a display color; MarineMap draws them as a toggleable overlay.
    areas: [] as { name: string; color?: string; geojson: any }[],

    numUpdates: 0,
    status: "Not connected yet",
    statusLastError: new Date(),
    lastData: new Date(),

    partConfig: {},
    // Component name -> Viam config folder name (see updateComponentFolders).
    componentFolders: {} as Record<string, string>,
    // Bindable from MarineMap — true when both the "ais" and
    // "ais-track" layer toggles are on. We skip the all_history poll
    // when this is false; per-vessel history is still fetched on
    // popup-open via onBoatPopupOpen regardless of layer state.
    aisTracksNeeded: false,
    // Aircraft from an `adsb` sensor (erh:adsb:rtlsdr-adsb), refreshed
    // every 10s. Each entry is the raw per-aircraft reading map — fields
    // are sparse (only `hex`/`messages`/`last_seen_sec`/`seen_for_sec` are
    // always present), so MarineMap renders the hover detail by iterating
    // whatever keys are actually there rather than a fixed list.
    aircraft: [] as Record<string, any>[],
    enlargedImage: null,
    shortGraphRange:
      typeof window !== "undefined" &&
      new URLSearchParams(window.location.search).get("shortGraph") === "1",
    hideDataPanel: getCookie("hideDataPanel") === "1",
    // Historical date range view. When set, the map track (+ depth) and the
    // gauge / sea-temp graphs show this window, loaded from the cold store,
    // and the live history polls leave them alone. Null = live view.
    // Seeded from ?histStart=&histEnd= so a view can be bookmarked.
    historyRange: (typeof window !== "undefined"
      ? rangeFromParams(new URLSearchParams(window.location.search))
      : null) as HistoryRange | null,
    historyLoading: false,
    historyError: null as string | null,
    // Bumped after a range loads so MarineMap fits the view to the track.
    historyFitRequest: 0,
    // Day-chunk queries finished / total while a range loads.
    historyProgress: null as { done: number; total: number } | null,
  });

  const SETTINGS_COOKIE_OPTS = { expires: 365, sameSite: "lax" as const, path: "/" };

  function toggleHideDataPanel() {
    globalData.hideDataPanel = !globalData.hideDataPanel;
    setCookie("hideDataPanel", globalData.hideDataPanel ? "1" : "0", SETTINGS_COOKIE_OPTS);
  }

  // Night mode (chart-tile inversion, applied inside MarineMap). Manual
  // toggle via the top-right button; auto-switches on at sunset+15 min and
  // off at sunrise−15 min, edge-triggered so a manual override holds until
  // the next sun boundary rather than being stomped every minute.
  let nightMode = $state(getCookie("nightMode") === "1");
  function setNightMode(on: boolean) {
    nightMode = on;
    setCookie("nightMode", on ? "1" : "0", SETTINGS_COOKIE_OPTS);
  }
  let lastAutoNight: boolean | null = null;
  function autoNightTick() {
    const lat = globalData.pos.getLat();
    const lng = globalData.pos.getLng();
    if (lat === 0 && lng === 0) return; // no fix yet
    const want = isNightAt(new Date(), lat, lng);
    if (want !== lastAutoNight) {
      // Only act on a boundary crossing (or the first evaluation).
      if (lastAutoNight !== null || want !== nightMode) setNightMode(want);
      lastAutoNight = want;
    }
  }
  $effect(() => {
    autoNightTick();
    const id = setInterval(autoNightTick, 60 * 1000);
    return () => clearInterval(id);
  });

  // The AIS boat list and each boat's position history are kept out of
  // globalData on purpose. globalData is deeply reactive: everything read
  // from it comes back wrapped, and every field read inside an effect gets
  // its own tracking signal. A fleet's history is hundreds of boats times
  // thousands of points (10 MB on a busy day), and drawing tracks walks all
  // of it — through the wrappers that is millions of signals. Both are only
  // ever replaced whole, so `aisBoats` is
  // $state.raw (reassignment still updates the map) and the history cache is
  // a plain object.
  let aisBoats = $state.raw<BoatInfo[]>([]);
  // Per-MMSI position history from the viamboat ais module's `all_history`
  // DoCommand. Each tick that rebuilds aisBoats attaches the matching entry
  // as boat.positionHistory.
  let aisHistoryByMmsi: Record<string, PositionPoint[]> = {};
  // True while an all_history poll is outstanding (see fetchAllAisHistory).
  let aisHistoryInFlight = false;

  var globalConfig = $state({
    movementSensorName: "",
    movementSensorProps: {},
    movementSensorAlternates: [],
    movementSensorForQuery: "",

    aisSensorName: "",
    aisWebSenderNames: [] as string[],
    adsbSensorName: "",
    anchorAlarmName: "",
    airstreamName: "",
    navServiceName: "",
    baseName: "",
    routeSensorName: "",
    seatempSensorName: "",
    depthSensorName: "",
    windSensorName: "",
    spotZeroFWSensorName: "",
    spotZeroSWSensorName: "",
    seakeeperSensorName: "",
    acPowers: [],
    vicPowerNames: [],
    vicDoorsSensorName: "",

    zoomModifier: 0,
  });

  // Airstream (viamboat aisstream) state. The map's "airstream" layer toggle
  // controls whether we fetch from the global aisstream feed and feed bounding
  // boxes to it. Until the bounding box is set we don't do anything — that's
  // the contract on the airstream component itself, mirrored on the client.
  let airstreamLayerActive = $state(false);
  let airstreamBboxDebounce: number | undefined;

  function gotNewData() {
    globalData.lastData = new Date();
  }

  function errorHandlerMaker(m) {
    return function (e) {
      return errorHandler(e, m);
    };
  }

  // Last ADS-B error text, so a persistently unavailable decoder is
  // reported once rather than every 10 s. Cleared on the next success.
  var adsbLastError = "";

  function errorHandler(e, context) {
    globalData.statusLastError = new Date();
    if (context) {
      globalLogger.error(context + " : " + e);
    } else {
      globalLogger.error(e);
    }
    var s = e.toString();
    globalData.status = "Error: " + s;
    if (context) {
      globalData.status = context + " : " + globalData.status;
    }

    var reset = false;

    var diff = new Date() - globalData.lastData;

    if (diff > 1000 * 30) {
      reset = true;
    }

    if (s.indexOf("SESSION_EXPIRED") >= 0) {
      reset = true;
    }

    if (reset && new Date() - globalClientLastReset > 1000 * 30) {
      globalLogger.warn("Forcing reconnect b/c session_expired");
      globalData.status = "Forcing reconnect b/c of error: " + e.toString();
      // Close the client we're abandoning. Dropping the reference alone leaks
      // it: its WebRTC connection, its listeners and its own reconnect loop
      // all stay alive beside the replacement, one more per forced reconnect.
      const stale = globalClient;
      globalClient = null;
      if (stale) {
        try {
          stale.removeAllListeners?.();
          Promise.resolve(stale.disconnect()).catch(() => {});
        } catch {
          // already gone
        }
      }
      globalClientLastReset = new Date();
    }
  }

  function doUpdate(loopNumber: number, client: VIAM.RobotClient) {
    const msClient = new VIAM.MovementSensorClient(client, globalConfig.movementSensorName);

    msClient
      .getPosition()
      .then((p) => {
        gotNewData();

        var myPos = new Coordinate(p.coordinate.latitude, p.coordinate.longitude);
        globalData.pos = myPos;

        // eslint-disable-next-line no-constant-condition
        if (false) {
          // this is being stupid on mobile
          var gpsFormatter = new DecimalMinutes();
          gpsFormatter.setSeparator("\n").useCardinalLetters(true);

          globalData.posString = gpsFormatter.format(myPos);
        } else {
          globalData.posString =
            p.coordinate.latitude.toFixed(5) + ", " + p.coordinate.longitude.toFixed(5);
        }
      })
      .catch(errorHandlerMaker("movement sensor"));

    msClient
      .getLinearVelocity()
      .then((v) => {
        globalData.speed = v.y * 1.94384;
      })
      .catch(errorHandlerMaker("linear velocity"));

    msClient
      .getCompassHeading()
      .then((ch) => {
        globalData.heading = ch;
      })
      .catch(errorHandlerMaker("compass"));

    msClient
      .getReadings()
      .then((r) => {
        var cog =
          r["Course Over Ground"] ??
          r["course_over_ground"] ??
          r["CourseOverGround"] ??
          r["cog"] ??
          r["COG"];
        if (typeof cog === "number" && !isNaN(cog)) {
          globalData.cog = cog;
        }
      })
      .catch(errorHandlerMaker("cog"));

    if (globalConfig.seatempSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.seatempSensorName)
        .getReadings()
        .then((t) => {
          if (!isNaN(t.Temperature)) {
            globalData.temp = 32 + t.Temperature * 1.8;
          }
        })
        .catch(errorHandlerMaker("seatemp"));
    }

    if (globalConfig.depthSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.depthSensorName)
        .getReadings()
        .then((d) => {
          globalData.depth = d.Depth * 3.28084;
        })
        .catch((e) => {
          globalConfig.depthSensorName = "";
          errorHandler(e, "depth");
        });
    }

    if (globalConfig.windSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.windSensorName)
        .getReadings()
        .then((d) => {
          if (d["Reference"] == "True (ground referenced to North)") {
            globalData.windAngle = d["Wind Angle"];
            globalData.windSpeed = d["Wind Speed"] * 1.94384;
          }
        })
        .catch((e) => {
          globalConfig.windSensorName = "";
          errorHandler(e, "wind");
        });
    }

    if (globalConfig.spotZeroFWSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.spotZeroFWSensorName)
        .getReadings()
        .then((d) => {
          globalData.spotZeroFW = d["Product Water Flow"] * 0.00440287;
        })
        .catch((e) => {
          globalConfig.spotZeroFWSensorName = "";
          errorHandler(e, "spot zero fw");
        });
    }

    if (globalConfig.spotZeroSWSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.spotZeroSWSensorName)
        .getReadings()
        .then((d) => {
          globalData.spotZeroSW = d["Product Water Flow"] * 0.00440287;
        })
        .catch((e) => {
          globalConfig.spotZeroSWSensorName = "";
          errorHandler(e, "spot zero sw");
        });
    }

    if (globalConfig.seakeeperSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.seakeeperSensorName)
        .getReadings()
        .then((d) => {
          globalData.seakeeperData = d;
        })
        .catch((e) => {
          globalConfig.seakeeperSensorName = "";
          errorHandler(e, "seakeeper");
        });
    }

    globalConfig.acPowers.forEach((acPowerName) => {
      new VIAM.SensorClient(client, acPowerName)
        .getReadings()
        .then((d) => {
          var n = acPowerName.split("ac-")[1];
          globalData.acPowers[n] = d;
          globalData.acPowerData = true;
        })
        .catch(errorHandlerMaker(acPowerName));
    });

    if (loopNumber % 15 == 3) {
      globalConfig.vicPowerNames.forEach((powerName) => {
        new VIAM.SensorClient(client, powerName)
          .getReadings()
          .then((d) => {
            globalData.vicPowers[powerName] = d;
          })
          .catch(errorHandlerMaker(powerName));
      });

      if (globalConfig.vicDoorsSensorName != "") {
        new VIAM.SensorClient(client, globalConfig.vicDoorsSensorName)
          .getReadings()
          .then((d) => {
            globalData.vicDoors = d;
          })
          .catch(errorHandlerMaker(globalConfig.vicDoorsSensorName));
      }
    }

    if (globalConfig.routeSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.routeSensorName)
        .getReadings()
        .then((raw) => {
          globalData.route = raw;
        })
        .catch(function (_e) {
          globalData.route = {};
        });
    }

    if (globalConfig.anchorAlarmName != "") {
      new VIAM.GenericComponentClient(client, globalConfig.anchorAlarmName)
        .doCommand(VIAM.Struct.fromJson({ anchor_status: true }))
        .then((r) => (anchorStatus = parseAnchorReadings(r)))
        .catch((e) => {
          anchorStatus = null;
          errorHandler(e, "anchor alarm");
        });
    }

    if (globalConfig.navServiceName != "") {
      new VIAM.NavigationClient(client, globalConfig.navServiceName)
        .getNavigationStatus()
        .then(applyNavStatus)
        .catch((e) => {
          applyNavStatus(undefined);
          errorHandler(e, "navigation");
        });
    }

    if (loopNumber % 30 == 2) {
      globalData.allResources.forEach((r) => {
        if (r.subtype != "sensor") {
          return;
        }
        if (r.name.indexOf("fuel") < 0 && r.name.indexOf("freshwater") < 0) {
          return;
        }

        var sp = r.name.split(":");
        var name = sp[sp.length - 1];

        new VIAM.SensorClient(client, r.name)
          .getReadings()
          .then((raw) => {
            globalData.gauges[name] = raw;
            // Only successful reads enter the rate series — same rule as
            // mobile's levelIsFresh: a carried-forward level would read as
            // "burning nothing" and blank the rate.
            if (typeof raw?.Level === "number") {
              tankSeries[name] = pushLevelSample(tankSeries[name] ?? [], {
                t: Date.now(),
                v: raw.Level,
              });
            }
          })
          .catch(errorHandlerMaker(r.name));
      });
    }

    // AIS + airstream poll at 10 s, faster than the 30 s gauge poll because
    // boat positions move continuously and the airstream feed accumulates
    // websocket messages between fetches.
    if (loopNumber % 10 == 2) {
      // Each fetch is tagged with a source label ("ais" / "web" /
      // "airstream") so the map's layer panel can filter web-sender boats
      // independently of regular AIS.
      const withSource = (p: Promise<{ boat: any; ts: number }[]>, source: string) =>
        p.then((list) => list.map((e) => ({ ...e, source })));
      const aisFetches: Promise<{ boat: any; ts: number; source: string }[]>[] = [];
      if (globalConfig.aisSensorName != "") {
        aisFetches.push(
          withSource(fetchBoatsFromSensor(client, globalConfig.aisSensorName, "ais"), "ais")
        );
      }
      for (const senderName of globalConfig.aisWebSenderNames) {
        aisFetches.push(
          withSource(fetchBoatsFromWebSender(client, senderName, "ais-web-sender"), "web")
        );
      }
      // Airstream is gated on the layer toggle: only fetch when the user
      // has selected it, since the airstream sensor itself is idle until
      // we send it a bounding box.
      if (globalConfig.airstreamName != "" && airstreamLayerActive) {
        aisFetches.push(
          withSource(
            fetchBoatsFromSensor(client, globalConfig.airstreamName, "airstream"),
            "airstream"
          )
        );
      }
      if (aisFetches.length === 0) {
        aisBoats = [];
      } else {
        Promise.all(aisFetches).then((sources) => {
          // Merge sources by mmsi, keeping the entry with the latest
          // Timestamp but remembering every source that reported the boat —
          // the map needs the full set so a boat seen by both regular AIS
          // and a web sender stays visible when only the web-senders layer
          // is toggled off.
          const byMmsi = new Map<string, { boat: any; ts: number; from: Set<string> }>();
          for (const src of sources) {
            for (const e of src) {
              const existing = byMmsi.get(e.boat.mmsi);
              if (!existing) {
                byMmsi.set(e.boat.mmsi, { boat: e.boat, ts: e.ts, from: new Set([e.source]) });
              } else {
                existing.from.add(e.source);
                if (e.ts > existing.ts) {
                  existing.boat = e.boat;
                  existing.ts = e.ts;
                }
              }
            }
          }
          // Attach module-side position history (from the last
          // all_history poll) by MMSI. Boats with no recorded history
          // get an empty array — the historical renderer no-ops on
          // those, matching the previous "no track yet" behaviour.
          aisBoats = Array.from(byMmsi.values()).map((v) => ({
            ...v.boat,
            sources: Array.from(v.from),
            positionHistory: aisHistoryByMmsi[v.boat.mmsi],
          }));
        });
      }
    }

    // ADS-B aircraft, every 10 s (offset from the AIS fetch so the two
    // don't share a tick). The module returns an *error* rather than an
    // empty list when the decoder is down, so a dead dongle is
    // distinguishable from empty skies — but that would otherwise pin the
    // status bar to an error on every tick while it starts up, so we only
    // surface a message when it changes.
    if (loopNumber % 10 == 4 && globalConfig.adsbSensorName != "") {
      new VIAM.SensorClient(client, globalConfig.adsbSensorName)
        .getReadings()
        .then((raw) => {
          adsbLastError = "";
          const list = raw?.aircraft;
          globalData.aircraft = Array.isArray(list) ? (list as Record<string, any>[]) : [];
        })
        .catch((e) => {
          globalData.aircraft = [];
          const s = e?.toString() ?? "";
          if (s !== adsbLastError) {
            adsbLastError = s;
            errorHandler(e, "adsb");
          }
        });
    }

    // Poll all_history every 10 s, on the same cadence as the AIS
    // position fetch above (offset by 3 ticks so the two requests
    // don't pile up). Gated on aisTracksNeeded so toggling the AIS
    // track layer off stops the network/CPU work — single-vessel
    // history is still fetched on popup-open via onBoatPopupOpen.
    // Web senders store history the same way the ais sensor does, so
    // they're polled too.
    if (
      loopNumber % 10 == 5 &&
      (globalConfig.aisSensorName != "" || globalConfig.aisWebSenderNames.length > 0) &&
      globalData.aisTracksNeeded
    ) {
      fetchAllAisHistory(client);
    }
  }

  // Convert one vessel's raw history samples from the viamboat module
  // into PositionPoint[] consumable by MarineMap's historical track
  // renderer. Discards entries missing valid lat/lng. Created is the
  // wall-clock ingest time; falls back to Timestamp (vessel-reported)
  // when missing. Either is monotonic enough for the renderer.
  function aisSamplesToPoints(samples: any[]): PositionPoint[] {
    const points: PositionPoint[] = [];
    for (const s of samples) {
      if (!s || !Array.isArray(s.Location) || s.Location.length < 2) continue;
      const lat = Number(s.Location[0]);
      const lng = Number(s.Location[1]);
      if (!Number.isFinite(lat) || !Number.isFinite(lng)) continue;
      const tsRaw = s.Created ?? s.Timestamp;
      const ts = tsRaw ? new Date(tsRaw) : new Date(0);
      points.push({ lat, lng, ts });
    }
    return points;
  }

  // An AIS history source: the regular ais sensor is a sensor
  // component, web senders are generic components — same DoCommand
  // contract, different client class.
  type AisSource = { name: string; web: boolean };

  function aisHistoryClient(client: any, src: AisSource) {
    return src.web
      ? new VIAM.GenericComponentClient(client, src.name)
      : new VIAM.SensorClient(client, src.name);
  }

  async function historyFromSource(
    client: any,
    src: AisSource
  ): Promise<Record<string, PositionPoint[]>> {
    const result = (await aisHistoryClient(client, src).doCommand(
      VIAM.Struct.fromJson({ command: "all_history" })
    )) as Record<string, any>;
    const byMmsi: Record<string, PositionPoint[]> = {};
    for (const mmsi in result) {
      const samples = result[mmsi];
      if (!Array.isArray(samples)) continue;
      const points = aisSamplesToPoints(samples);
      if (points.length > 0) byMmsi[mmsi] = points;
    }
    return byMmsi;
  }

  // Poll every configured AIS source's history — the regular ais sensor
  // and any web senders, which share the all_history DoCommand — and
  // merge by MMSI. The regular sensor is merged last so it wins when
  // both report a vessel; web senders mainly fill in boats only they
  // can see.
  async function fetchAllAisHistory(client: any) {
    // One poll at a time. A busy area's history is a multi-MB reply that can
    // take most of a minute over the boat's link — far longer than the 10 s
    // poll interval — so unguarded polls stack up, each slowing the others.
    if (aisHistoryInFlight) return;
    aisHistoryInFlight = true;
    try {
      await fetchAllAisHistoryOnce(client);
    } finally {
      aisHistoryInFlight = false;
    }
  }

  async function fetchAllAisHistoryOnce(client: any) {
    const sources: AisSource[] = globalConfig.aisWebSenderNames.map((n) => ({
      name: n,
      web: true,
    }));
    if (globalConfig.aisSensorName != "") {
      sources.push({ name: globalConfig.aisSensorName, web: false });
    }
    const results = await Promise.all(
      sources.map(async (src) => {
        try {
          return await historyFromSource(client, src);
        } catch (e: any) {
          errorHandler(e, "ais history [" + src.name + "]");
          return {} as Record<string, PositionPoint[]>;
        }
      })
    );
    aisHistoryByMmsi = Object.assign({}, ...results);
    // Show the new history now rather than at the next position poll.
    aisBoats = aisBoats.map((b) => ({ ...b, positionHistory: aisHistoryByMmsi[b.mmsi ?? ""] }));
  }

  // Fetch one vessel's history on demand — fired when the user clicks
  // an AIS boat. Avoids the 60s wait for the next all_history poll so
  // the popup-focused boat's track shows up immediately. The cached
  // entry is updated and the matching aisBoats row's positionHistory
  // is replaced so the renderer sees fresh data without a 10s lag.
  // Web senders answer the same `history` command; sources are tried
  // in the order this boat was actually seen by (ais first when both),
  // stopping at the first that has samples.
  async function fetchAisBoatHistory(mmsi: string) {
    if (!globalClient) return;
    const boat = aisBoats.find((b) => b.mmsi === mmsi);
    const webFirst = boat?.sources?.includes("web") && !boat?.sources?.includes("ais");
    const web: AisSource[] = globalConfig.aisWebSenderNames.map((n) => ({ name: n, web: true }));
    const ais: AisSource[] = globalConfig.aisSensorName
      ? [{ name: globalConfig.aisSensorName, web: false }]
      : [];
    const sources = webFirst ? [...web, ...ais] : [...ais, ...web];
    for (const src of sources) {
      try {
        const result = (await aisHistoryClient(globalClient, src).doCommand(
          VIAM.Struct.fromJson({ command: "history", mmsi: Number(mmsi) })
        )) as Record<string, any>;
        const samples = result[mmsi];
        if (!Array.isArray(samples)) continue;
        const points = aisSamplesToPoints(samples);
        if (points.length === 0) continue;
        aisHistoryByMmsi[mmsi] = points;
        aisBoats = aisBoats.map((b) => (b.mmsi === mmsi ? { ...b, positionHistory: points } : b));
        return;
      } catch (e: any) {
        errorHandler(e, "ais boat history [" + src.name + "]");
      }
    }
  }

  // MarineMap fires this when the user clicks a boat. AIS passes the
  // numeric MMSI; myBoat passes a UUID partId. The regex routes only
  // the AIS case to the per-vessel history fetch.
  function onBoatPopupOpen(boatId?: string) {
    if (!boatId || !/^\d+$/.test(boatId)) return;
    fetchAisBoatHistory(boatId);
  }

  // parseAisReadings converts a map<mmsi, {Timestamp, Location, Heading,
  // COG, SOG, Name, ...}> of AIS-shaped readings into boat entries.
  // Non-object values (like the ais-web-sender's "total" count) are
  // skipped. Returned entries carry the parsed Timestamp ms so the caller
  // can dedupe across multiple sources by recency.
  function parseAisReadings(raw: any): { boat: any; ts: number }[] {
    const out: { boat: any; ts: number }[] = [];
    for (const mmsi in raw) {
      const rawBoat = raw[mmsi];
      if (
        rawBoat == null ||
        typeof rawBoat !== "object" ||
        rawBoat.Location == null ||
        rawBoat.Location.length != 2 ||
        rawBoat.Location[0] == null
      ) {
        continue;
      }
      // Both sources serialize Timestamp as RFC822Z. new Date() handles
      // it; on parse failure fall back to 0 so any other source wins.
      let ts = 0;
      if (typeof rawBoat.Timestamp === "string") {
        const parsed = Date.parse(rawBoat.Timestamp);
        if (!Number.isNaN(parsed)) ts = parsed;
      }
      // Field names vary slightly between AIS sources (Cog vs COG, etc).
      // Try the common variants and skip whatever the sensor doesn't set.
      const cog =
        typeof rawBoat.Cog === "number"
          ? rawBoat.Cog
          : typeof rawBoat.COG === "number"
            ? rawBoat.COG
            : typeof rawBoat.Course === "number"
              ? rawBoat.Course
              : undefined;
      const sog =
        typeof rawBoat.Sog === "number"
          ? rawBoat.Sog
          : typeof rawBoat.SOG === "number"
            ? rawBoat.SOG
            : typeof rawBoat.Speed === "number"
              ? rawBoat.Speed
              : 0;
      const length =
        typeof rawBoat.Length === "number" && rawBoat.Length > 0 ? rawBoat.Length : undefined;
      const beam =
        typeof rawBoat.Beam === "number" && rawBoat.Beam > 0
          ? rawBoat.Beam
          : typeof rawBoat.Width === "number" && rawBoat.Width > 0
            ? rawBoat.Width
            : undefined;
      const destination =
        typeof rawBoat.Destination === "string" && rawBoat.Destination.trim() !== ""
          ? rawBoat.Destination.trim()
          : undefined;
      out.push({
        boat: {
          name: rawBoat.Name || "",
          location: rawBoat.Location,
          speed: sog,
          heading: rawBoat.Heading || 0,
          cog,
          length,
          beam,
          destination,
          mmsi: mmsi,
        },
        ts,
      });
    }
    return out;
  }

  // fetchBoatsFromSensor pulls AIS-shaped readings from a viamboat sensor
  // (either the local `ais` model or the `aisstream` model — both return
  // the same map<mmsi, {...}> shape).
  function fetchBoatsFromSensor(
    client: any,
    name: string,
    label: string
  ): Promise<{ boat: any; ts: number }[]> {
    return new VIAM.SensorClient(client, name)
      .getReadings()
      .then(parseAisReadings)
      .catch((e: any) => {
        errorHandler(e, label);
        return [] as { boat: any; ts: number }[];
      });
  }

  // fetchBoatsFromWebSender pulls the boats a viamboat ais-web-sender
  // (generic component) is currently rebroadcasting, via its "sending"
  // DoCommand. Entries come back in the same aisFormat shape as the ais
  // sensor readings, keyed by user id, plus a "total" count that
  // parseAisReadings skips as a non-object.
  function fetchBoatsFromWebSender(
    client: any,
    name: string,
    label: string
  ): Promise<{ boat: any; ts: number }[]> {
    return new VIAM.GenericComponentClient(client, name)
      .doCommand(VIAM.Struct.fromJson({ command: "sending" }))
      .then(parseAisReadings)
      .catch((e: any) => {
        errorHandler(e, label);
        return [] as { boat: any; ts: number }[];
      });
  }

  // Send a DoCommand to the airstream sensor, no-op if not configured or no
  // client. Airstream tolerates rapid re-subscriptions but each one drops the
  // current websocket and reconnects, so callers should debounce viewport
  // changes via onAirstreamBboxChange.
  function airstreamDoCommand(cmd: Record<string, any>) {
    if (!globalClient || !globalConfig.airstreamName) return;
    new VIAM.SensorClient(globalClient, globalConfig.airstreamName)
      .doCommand(VIAM.Struct.fromJson(cmd))
      .catch((e: any) => errorHandler(e, "airstream"));
  }

  // Bridge from the map: bbox=null means the layer was toggled off (or the
  // viewport became invalid). We send clear/set accordingly. Set calls are
  // debounced so dragging/zooming doesn't churn the airstream connection.
  function onAirstreamBboxChange(
    bbox: { minLon: number; minLat: number; maxLon: number; maxLat: number } | null
  ) {
    if (airstreamBboxDebounce !== undefined) {
      clearTimeout(airstreamBboxDebounce);
      airstreamBboxDebounce = undefined;
    }
    if (bbox == null) {
      airstreamLayerActive = false;
      airstreamDoCommand({ command: "clear_bounding_box" });
      return;
    }
    airstreamLayerActive = true;
    airstreamBboxDebounce = window.setTimeout(() => {
      airstreamBboxDebounce = undefined;
      airstreamDoCommand({
        command: "set_bounding_box",
        min_lat: bbox.minLat,
        max_lat: bbox.maxLat,
        min_lon: bbox.minLon,
        max_lon: bbox.maxLon,
      });
    }, 800);
  }

  function acPowerVoltAverage(data) {
    var total = 0;
    var num = 0;

    for (var k in data) {
      var dd = data[k];
      total += dd["Line-Neutral AC RMS Voltage"];
      num++;
    }

    return total / num;
  }

  function acPowerAmpAt(vvv, data) {
    var total = 0;

    for (var k in data) {
      var dd = data[k];
      var a = dd["AC RMS Current"];
      var v = dd["Line-Neutral AC RMS Voltage"];
      var w = a * v;
      total += w / vvv;
    }

    return total;
  }

  function filterFilteredCameras(all) {
    return all.filter((r) => {
      var lookFor = r.name + "-filtered";
      var temp = all.filter((r2) => {
        return r2.name == lookFor;
      });
      return temp.length == 0;
    });
  }

  function doCameraLoop(loopNumber: number, client: VIAM.RobotClient) {
    while (globalData.lastCameraTimes.length > 20) {
      globalData.lastCameraTimes.shift();
    }

    if (globalData.lastCameraTimes.length > 0) {
      var avg =
        globalData.lastCameraTimes.reduce((a, b) => a + b) / globalData.lastCameraTimes.length;
      var mod = Math.floor((avg * 20) / 1000);

      if (mod > 0 && loopNumber > 4 && loopNumber % mod > 0) {
        return;
      }
    }

    var start = new Date();

    filterFilteredCameras(filterResources(globalData.allResources, "component", "camera")).forEach(
      (r) => {
        var cc = findComponentConfig(r.name);
        var skip = cc && cc.attributes && cc.attributes["chartplotter-hide"];

        if (skip) {
          if (removeCamera(r.name)) {
            console.log("removed camera: " + r.name);
          }
          return;
        }

        if (globalData.cameraNames.indexOf(r.name) < 0) {
          globalData.cameraNames.push(r.name);
          globalData.cameraNames.sort();
        }

        // One request per camera at a time. On a stalled link the replies
        // stop but this loop doesn't, so without the guard a request (and the
        // frame it eventually carries) queues up every second per camera.
        // A request older than CAMERA_REQUEST_STALE_MS is presumed lost.
        const startedAt = cameraInFlight[r.name];
        if (startedAt && Date.now() - startedAt < CAMERA_REQUEST_STALE_MS) {
          return;
        }
        const requestId = Date.now();
        cameraInFlight[r.name] = requestId;
        const requestDone = () => {
          if (cameraInFlight[r.name] === requestId) delete cameraInFlight[r.name];
        };

        new VIAM.CameraClient(client, r.name)
          .getImages()
          .finally(requestDone)
          .then(function (images) {
            const img = images.images[0].image;
            var ms = new Date() - start;
            globalData.lastCameraTimes.push(ms);
            var i = document.getElementById(r.name);
            if (i) {
              // Revoke old blob URL before creating new one to prevent memory leak
              if (cameraBlobUrls[r.name]) {
                URL.revokeObjectURL(cameraBlobUrls[r.name]);
              }
              const newUrl = URL.createObjectURL(new Blob([img]));
              cameraBlobUrls[r.name] = newUrl;
              i.src = newUrl;
            }
          })
          .catch((e) => {
            removeCamera(r.name);
            errorHandler(e, r.name);
          });
      }
    );
  }

  function removeCamera(n) {
    // Always free the blob URL — the camera may have been dropped via
    // a fetch error AFTER having posted one image (so cameraBlobUrls
    // holds a URL) but BEFORE its name was added to cameraNames, or
    // vice versa. Releasing here regardless catches both paths and
    // prevents the dict from growing as cameras come and go.
    if (cameraBlobUrls[n]) {
      URL.revokeObjectURL(cameraBlobUrls[n]);
      delete cameraBlobUrls[n];
    }
    var idx = globalData.cameraNames.indexOf(n);
    if (idx >= 0) {
      globalData.cameraNames.splice(idx, 1);
      return true;
    }
    return false;
  }

  function filterResourcesFirstMatchingName(resources, t, st, n) {
    var matching = filterResources(resources, t, st, n);
    if (matching.length > 0) {
      return matching[0].name;
    }
    return "";
  }

  function filterResourcesAllMatchingNames(resources, t, st, n) {
    var matching = filterResources(resources, t, st, n);
    var names = [];
    for (var r of matching) {
      names.push(r.name);
    }
    return names.sort();
  }

  // t - type
  // st - subtype
  // n - name regex
  function filterResources(resources, t, st, n) {
    var a = [];
    for (var r of resources) {
      if ((t != "", r.type != t)) {
        continue;
      }

      if ((st != "", r.subtype != st)) {
        continue;
      }

      if (n != null && !r.name.match(n)) {
        continue;
      }

      a.push(r);
    }

    return a;
  }

  async function updateResources(client: VIAM.RobotClient) {
    var resources = await client.resourceNames();
    globalData.allResources = resources;

    const machineStatus = await client.getMachineStatus();
    globalData.machineStatus = machineStatus;
    console.log(globalData.machineStatus);

    // Don't let a bad/absent GPS block the rest of resource discovery below.
    try {
      await setupMovementSensor(client, resources);
    } catch (error) {
      console.error("setupMovementSensor failed", error);
    }

    globalConfig.aisSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /\bais$/
    );
    globalConfig.adsbSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /\badsb$/
    );
    globalConfig.airstreamName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /\bairstream$/
    );
    globalConfig.navServiceName = filterResourcesFirstMatchingName(
      resources,
      "service",
      "navigation",
      null
    );
    globalConfig.baseName = filterResourcesFirstMatchingName(resources, "component", "base", null);
    globalConfig.routeSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /\broute$/
    );
    globalConfig.seatempSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /\bseatemp$/
    );
    globalConfig.depthSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /depth/
    );
    globalConfig.windSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /wind/
    );
    globalConfig.spotZeroFWSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /spotzero-fw/
    );
    globalConfig.spotZeroSWSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /spotzero-sw/
    );
    globalConfig.seakeeperSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /seakeeper/
    );
    globalConfig.acPowers = filterResourcesAllMatchingNames(
      resources,
      "component",
      "sensor",
      /\bac-\d-\d$/
    );
    globalConfig.vicPowerNames = filterResourcesAllMatchingNames(
      resources,
      "component",
      "sensor",
      /vic-power/
    );
    globalConfig.vicDoorsSensorName = filterResourcesFirstMatchingName(
      resources,
      "component",
      "sensor",
      /vic-doors/
    );

    await discoverAisWebSenders(client, resources);

    console.log("globalConfig", $state.snapshot(globalConfig));

    await discoverAreas(client, resources);
    await discoverAnchorAlarm(client, resources);

    await reportDisplayResources(client, resources);
  }

  // Report the resources we just picked to the chartplotter nav service, so
  // the module's LAN display API (/api/*, used by the tvOS app) can fall back
  // to them for anything its config doesn't name explicitly (config wins on
  // the module side). Best-effort: an older or third-party nav service just
  // errors on the unknown command and we move on.
  async function reportDisplayResources(client: VIAM.RobotClient, resources) {
    if (globalConfig.navServiceName == "") {
      return;
    }
    const cameras = filterFilteredCameras(filterResources(resources, "component", "camera"))
      .filter((r) => {
        const cc = findComponentConfig(r.name);
        return !(cc && cc.attributes && cc.attributes["chartplotter-hide"]);
      })
      .map((r) => r.name)
      .sort();
    try {
      await new VIAM.NavigationClient(client, globalConfig.navServiceName).doCommand(
        VIAM.Struct.fromJson({
          set_display_resources: {
            movement_sensor: globalConfig.movementSensorName,
            depth_sensor: globalConfig.depthSensorName,
            route_sensor: globalConfig.routeSensorName,
            cameras: cameras,
          },
        })
      );
    } catch (e) {
      console.log("set_display_resources not supported by nav service", e);
    }
  }

  // Discover viamboat ais-web-senders on the machine. Like areas, the model
  // isn't exposed via resourceNames, so we probe generic components with the
  // "sending" DoCommand: real senders answer with a numeric "total" (plus
  // the boats they're rebroadcasting); anything else errors or returns a map
  // without it and is skipped. Every match is kept — each one's boats are
  // then polled every AIS tick and merged into aisBoats like any other source.
  async function discoverAisWebSenders(client: VIAM.RobotClient, resources) {
    const found: string[] = [];
    for (const r of filterResources(resources, "component", "generic", null)) {
      try {
        const resp = (await new VIAM.GenericComponentClient(client, r.name).doCommand(
          VIAM.Struct.fromJson({ command: "sending" })
        )) as Record<string, any>;
        if (resp && typeof resp.total === "number") {
          found.push(r.name);
        }
      } catch (e) {
        // Not an ais-web-sender (DoCommand unimplemented or unrelated) — skip.
      }
    }
    globalConfig.aisWebSenderNames = found.sort();
  }

  // Find the chartplotter component, which runs the anchor alarm. Same probing
  // as above: only it answers "anchor_status" with an anchor alarm's readings.
  async function discoverAnchorAlarm(client: VIAM.RobotClient, resources) {
    for (const r of filterResources(resources, "component", "generic", null)) {
      try {
        const resp = await new VIAM.GenericComponentClient(client, r.name).doCommand(
          VIAM.Struct.fromJson({ anchor_status: true })
        );
        if (parseAnchorReadings(resp)) {
          globalConfig.anchorAlarmName = r.name;
          return;
        }
      } catch (e) {
        // Not a chartplotter, or one too old for the anchor alarm — skip.
      }
    }
    globalConfig.anchorAlarmName = "";
    anchorStatus = null;
  }

  // Discover `area` components on the machine and load their region
  // definitions. The model isn't exposed via resourceNames, so we probe every
  // generic component with {"get_area": true}: real area components answer with
  // a normalized GeoJSON FeatureCollection + color; anything else errors or
  // returns no geojson and is skipped. Areas are config-driven and static, so
  // this only needs to run on (re)discovery, not every poll tick.
  async function discoverAreas(client: VIAM.RobotClient, resources) {
    const generics = filterResources(resources, "component", "generic", null);
    const found: {
      name: string;
      color?: string;
      geojson: any;
      startDate?: string;
      endDate?: string;
      inSeason: boolean;
      folder?: string;
    }[] = [];
    for (const r of generics) {
      try {
        const resp = (await new VIAM.GenericComponentClient(client, r.name).doCommand(
          VIAM.Struct.fromJson({ get_area: true })
        )) as Record<string, any>;
        if (resp && resp.geojson) {
          // Every discovered area is loaded and gets a layer toggle. The
          // optional month-day window (MM-DD, recurring yearly) only decides
          // whether that toggle starts checked, so out-of-season areas stay
          // visible in the layer menu and can be turned on by hand.
          found.push({
            name: r.name,
            color: resp.color,
            geojson: resp.geojson,
            startDate: resp.start_date,
            endDate: resp.end_date,
            inSeason: areaVisibleToday(resp.start_date, resp.end_date),
          });
        }
      } catch (e) {
        // Not an area component (DoCommand unimplemented or unrelated) — skip.
      }
    }
    globalData.areas = found;
    if (found.length) {
      const offSeason = found.filter((a) => !a.inSeason).length;
      console.log(
        `loaded ${found.length} area(s)${offSeason ? `, ${offSeason} out of season` : ""}`,
        $state.snapshot(globalData.areas)
      );
    }
  }

  // Areas joined to their config folder. Kept derived rather than baked in at
  // discovery time: folders come from the cloud config loop, which is
  // independent of the robot-connect path that discovers areas, so either can
  // land first.
  const areasWithFolders = $derived(
    globalData.areas.map((a) => ({ ...a, folder: globalData.componentFolders[a.name] }))
  );

  // Today's local month-day as MM-DD, for comparing against area date windows.
  function localTodayMMDD(): string {
    const d = new Date();
    const p = (n: number) => String(n).padStart(2, "0");
    return `${p(d.getMonth() + 1)}-${p(d.getDate())}`;
  }

  // Whether an area with the given inclusive month-day window should show today.
  // Dates are MM-DD strings (or empty for open-ended); lexicographic comparison
  // matches calendar order for that fixed-width format. When both are set and
  // start > end the window wraps across the year end (e.g. 12-01..02-01), so
  // today matches if it's on/after start OR on/before end.
  function areaVisibleToday(startDate?: string, endDate?: string): boolean {
    const today = localTodayMMDD();
    if (startDate && endDate) {
      return startDate <= endDate
        ? today >= startDate && today <= endDate
        : today >= startDate || today <= endDate;
    }
    if (startDate && today < startDate) return false;
    if (endDate && today > endDate) return false;
    return true;
  }

  async function setupMovementSensor(client: VIAM.RobotClient, resources) {
    resources = filterResources(resources, "component", "movement_sensor", null);

    var allGpsNames = [];

    // pick best movement sensor
    var bestName = "";
    var bestScore = 0;
    var bestProp = {};

    for (var r of resources) {
      const msClient = new VIAM.MovementSensorClient(client, r.name);
      var prop;
      try {
        prop = await msClient.getProperties();
      } catch (error) {
        console.error("getProperties failed for " + r.name, error);
        continue;
      }

      var score = 0;
      if (prop.positionSupported) {
        console.log(r);
        allGpsNames.push(r.name);
        score++;
      }
      if (prop.linearVelocitySupported) {
        score++;
      }
      if (prop.compassHeadingSupported) {
        score++;
      }

      //console.log(r.name + " : " + score);

      if (score > bestScore || (score == bestScore && r.name.length < bestName.length)) {
        bestName = r.name;
        bestScore = score;
        bestProp = prop;
      }
    }

    globalConfig.movementSensorName = bestName;
    globalConfig.movementSensorProps = bestProp;
    globalConfig.movementSensorAlternates = allGpsNames;
  }

  async function updateAndLoop() {
    globalData.numUpdates++;

    var timeSinceLastError = new Date() - globalData.statusLastError;
    if (timeSinceLastError > 120 * 1000) {
      globalData.status = "";
    }

    if (!globalClient) {
      try {
        globalClient = await connect();
        await updateResources(globalClient);
      } catch (error) {
        globalData.status = "Connect failed: " + error;
        globalClient = null;
      }
    } else if (globalData.numUpdates % 120 == 0) {
      await updateResources(globalClient);
    }

    var client = globalClient;

    if (client) {
      doUpdate(globalData.numUpdates, client);
      doCameraLoop(globalData.numUpdates, client);
    }

    updateLoopTimeout = setTimeout(updateAndLoop, 1000);
    if (globalData.numUpdates == 1) {
      cloudLoopTimeout = setTimeout(updateCloudDataAndLoop, 1000);
    }
  }

  function getHostAndCredentials() {
    const urlParams = new URLSearchParams(window.location.search);

    var host = urlParams.get("host");
    var apiKey = urlParams.get("api-key");
    var authEntity = urlParams.get("authEntity");

    if (!host || host == "") {
      host = getCookie("host");
      apiKey = getCookie("api-key");
      authEntity = getCookie("api-key-id");
    }

    if (!host || host == "") {
      // App-embedded path form: /machine/<id>/… — the machine's credentials are
      // in a cookie named for its id. On any shorter path (the dev server and
      // the standalone `make run` server both serve at "/") the segment is
      // undefined, and getCookie(undefined) hands back the whole cookie jar as
      // an object — JSON.parse then chokes on "[object Object]" and takes
      // startup down with it. Require an actual id, and an actual string.
      const machineId = window.location.pathname.split("/")[2];
      const rawCookie = machineId ? getCookie(machineId) : undefined;
      if (typeof rawCookie === "string" && rawCookie !== "") {
        try {
          const x = JSON.parse(rawCookie);
          host = x.hostname;
          authEntity = x.id;
          apiKey = x.key;
        } catch (e) {
          // A malformed machine cookie means "no credentials here", not a dead
          // app: fall through and let the caller treat it as chart-only.
          globalLogger.warn(`ignoring unparseable credentials cookie for ${machineId}: ${e}`);
        }
      }
    }

    const credential = {
      type: "api-key",
      payload: apiKey,
      authEntity: authEntity,
    };

    return [host, credential];
  }

  async function updateCloudDataAndLoop() {
    const [, credential] = getHostAndCredentials();

    if (!globalCloudClient) {
      try {
        var opts: VIAM.ViamClientOptions = {
          serviceHost: "https://app.viam.com",
          credentials: credential,
        };

        var userTokenCookie = getCookie("userToken");
        if (userTokenCookie) {
          const startIndex = userTokenCookie.indexOf("{");
          const endIndex = userTokenCookie.indexOf("}");
          userTokenCookie = userTokenCookie.slice(startIndex, endIndex + 1);

          const { access_token: accessToken } = JSON.parse(userTokenCookie);
          opts.credentials = {
            type: "access-token",
            payload: accessToken,
          };
          console.log("new credentials", opts.credentials);
        }

        globalCloudClient = await VIAM.createViamClient(opts);
        // Opened with ?histStart/histEnd: load that window now that we can.
        if (globalData.historyRange) loadHistoryRange();
      } catch (error) {
        console.log("cannot connect to cloud: " + error);
      }
    }

    if (globalCloudClient) {
      try {
        await updateMachineConfig(globalCloudClient.appClient);
        await updateGaugeGraphs(globalCloudClient.dataClient);
      } catch (error) {
        console.log("updateGaugeGraphs error: " + error);
      }
    }

    cloudLoopTimeout = setTimeout(updateCloudDataAndLoop, 1000);
  }

  // The cloud loop ticks every second, but the machine's config changes a few
  // times a day at most, so only ask the cloud for it every
  // MACHINE_CONFIG_POLL_MS. And only publish it when the text actually
  // changed: assigning a freshly parsed copy re-runs everything that reads the
  // config or the folders (the map re-parsed and redrew every area's GeoJSON
  // each time).
  const MACHINE_CONFIG_POLL_MS = 30 * 1000;
  let machineConfigLastFetch = 0;
  let machineConfigLastJson = "";

  async function updateMachineConfig(ac) {
    if (Date.now() - machineConfigLastFetch < MACHINE_CONFIG_POLL_MS) return;

    const part = await ac.getRobotPart(globalClientCloudMetaData.machinePartId);

    if (!part || !part.part) {
      throw new Error("Failed to get robot part: part or part.part is undefined");
    }
    machineConfigLastFetch = Date.now();

    if (part.configJson && part.configJson !== machineConfigLastJson) {
      const parsed = JSON.parse(part.configJson);
      globalData.partConfig = parsed;
      await updateComponentFolders(ac, parsed);
      machineConfigLastJson = part.configJson;
    }
  }

  // Map component name -> config-folder name, from the Viam app's `ui_folder`
  // marker. Folders are a cloud-config concept: viam-server strips them before
  // modules see their config and they're absent from resource names, so the
  // only way to learn them is the authored config we already fetch here.
  // Components added by a fragment aren't in the part's own component list, so
  // each referenced fragment is fetched and merged in too.
  async function updateComponentFolders(ac, partConfig) {
    const folders: Record<string, string> = {};

    const collect = (cfg: any) => {
      for (const c of cfg?.components ?? []) {
        const folder = c?.ui_folder?.name;
        if (c?.name && folder) folders[c.name] = folder;
      }
    };

    collect(partConfig);

    for (const f of partConfig?.fragments ?? []) {
      if (!f?.id) continue;
      // Fragment configs are immutable per version, so fetch each one once.
      if (!fragmentConfigCache.has(f.id)) {
        try {
          const frag = await ac.getFragment(f.id);
          // .fragment is a protobuf Struct; toJson() unwraps it to plain JSON.
          const raw: any = frag?.fragment;
          fragmentConfigCache.set(f.id, raw?.toJson ? raw.toJson() : (raw ?? null));
        } catch (error) {
          console.log("cannot load fragment " + f.id + ": " + error);
          fragmentConfigCache.set(f.id, null);
        }
      }
      collect(fragmentConfigCache.get(f.id));
    }

    globalData.componentFolders = folders;
  }

  function findComponentConfig(n) {
    if (!globalData.partConfig) {
      return null;
    }

    if (!globalData.partConfig.components) {
      return null;
    }

    for (var i = 0; i < globalData.partConfig.components.length; i++) {
      var c = globalData.partConfig.components[i];
      if (c.name == n) {
        return c;
      }
    }
    return null;
  }

  function _isComponentMethodHot(n, method) {
    var c = findComponentConfig(n);
    if (!c) {
      return false;
    }

    var scs = c["service_configs"];
    if (!scs) {
      return false;
    }
    scs = scs.filter((x) => x["type"] == "data_manager");
    for (var i = 0; i < scs.length; i++) {
      var sc = scs[i];
      var cm = sc["attributes"]["capture_methods"];
      if (!cm) {
        continue;
      }
      var p = cm.filter((x) => x["method"] == method);
      if (p.length < 1) {
        continue;
      }
      var pp = p[0];
      if (pp["recent_data_store"] && pp["recent_data_store"]["stored_hours"] >= 24) {
        return true;
      }
    }

    return false;
  }

  // The historical sparklines all bucket readings by year-month-day
  // hour:minute and use the resulting string as the chart's _id key.
  // `minuteExpr` lets a caller swap in a coarser minute term (e.g.
  // 15-minute buckets) without rebuilding the surrounding $concat.
  // `hourExpr` does the same for the hour term (multi-hour buckets in the
  // historical date-range view; see lib/historyRange.ts).
  function bucketIdConcat(minuteExpr?: any, hourExpr?: any) {
    return {
      $concat: [
        { $toString: { $substr: [{ $year: "$time_received" }, 2, -1] } },
        "-",
        { $toString: { $month: "$time_received" } },
        "-",
        { $toString: { $dayOfMonth: "$time_received" } },
        " ",
        hourExpr ?? { $toString: { $hour: "$time_received" } },
        ":",
        minuteExpr ?? { $toString: { $minute: "$time_received" } },
      ],
    };
  }

  // Resolve the data-client scope for a component and pre-serialize a
  // standard tabular-data pipeline that starts with a $match for that
  // component. Callers pass the rest of the pipeline (group / sort /
  // limit) plus optional method_name / time_received filters.
  async function buildTabularQuery(
    componentName: string,
    pipeline: Record<string, any>[],
    opts: { methodName?: string; startTime?: Date; endTime?: Date } = {}
  ): Promise<{ scope: any; query: any[]; leaf: string }> {
    var scope = await dataClientForComponent(componentName);
    var leaf = componentName.split(":").pop() || componentName;
    var match: any = {
      location_id: scope.locationId,
      robot_id: scope.robotId,
      component_name: leaf,
    };
    if (opts.methodName) match.method_name = opts.methodName;
    if (opts.startTime || opts.endTime) {
      match.time_received = {};
      if (opts.startTime) match.time_received.$gte = opts.startTime;
      if (opts.endTime) match.time_received.$lte = opts.endTime;
    }
    var query = [BSON.serialize({ $match: match }), ...pipeline.map((s) => BSON.serialize(s))];
    return { scope, query, leaf };
  }

  // Run a tabular-data query with optional hot→cold fallback. Logs a
  // single line per call with row count, elapsed ms, and which path
  // (hot/cold and host/remote/host-fallback-remote) handled it.
  async function runTabularQuery(
    label: string,
    scope: any,
    query: any[],
    opts: { hot?: boolean; coldFallback?: boolean; errors?: string[] } = {}
  ): Promise<any[]> {
    var hot = opts.hot !== false; // default true
    var t0 = performance.now();
    var source = hot ? "hot" : "cold";
    var data: any[] = [];
    try {
      data = await scope.dc.tabularDataByMQL(scope.orgId, query, hot);
    } catch (e: any) {
      console.log(label + ": " + source + " threw:", e?.message || String(e));
      opts.errors?.push(label + ": " + (e?.message || String(e)));
    }
    if (data.length === 0 && opts.coldFallback && hot) {
      source = "cold";
      try {
        data = await scope.dc.tabularDataByMQL(scope.orgId, query, false);
      } catch (e: any) {
        console.log(label + ": cold fallback threw:", e?.message || String(e));
        opts.errors?.push(label + ": " + (e?.message || String(e)));
      }
    }
    var elapsed = Math.round(performance.now() - t0);
    console.log(
      label +
        ": " +
        data.length +
        " rows in " +
        elapsed +
        "ms (" +
        source +
        " via " +
        scope.source +
        ")"
    );
    return data;
  }

  async function getDataViaMQL(_dc, g, startTime, shortRange) {
    var minuteExpr = shortRange
      ? { $toString: { $minute: "$time_received" } }
      : {
          $toString: {
            $multiply: [15, { $floor: { $divide: [{ $minute: "$time_received" }, 15] } }],
          },
        };
    var limit = shortRange ? 4 * 60 : 24 * 4;
    var built = await buildTabularQuery(
      g,
      [
        {
          $group: {
            _id: bucketIdConcat(minuteExpr),
            ts: { $min: "$time_received" },
            min: { $min: "$data.readings.Level" },
            max: { $max: "$data.readings.Level" },
          },
        },
        { $sort: { ts: -1 } },
        { $limit: limit },
        { $sort: { ts: 1 } },
      ],
      { startTime }
    );
    return runTabularQuery("gauge[" + g + "]", built.scope, built.query);
  }

  async function positionHistoryMQL(dc, startTime) {
    if (globalConfig.movementSensorForQuery != "") {
      var res = await positionHistoryMQLNamed(dc, startTime, globalConfig.movementSensorForQuery);
      if (res.length > 0) {
        return res;
      }
    }

    for (var i = 0; i < globalConfig.movementSensorAlternates.length; i++) {
      var n = globalConfig.movementSensorAlternates[i];

      res = await positionHistoryMQLNamed(dc, startTime, n);
      if (res.length > 0) {
        globalConfig.movementSensorForQuery = n;
        return res;
      }
    }
    return res;
  }

  // Fetch the boat's recorded track for an explicit [t0, t1] window straight
  // from tabular data, independent of the in-memory ~7-day posHistory. The
  // Routes panel uses this to capture an arbitrary historical window as a
  // route. Returns minute-bucketed PositionPoint[] in chronological order
  // (matching positionHistoryMQLNamed's grouping), trying the same configured
  // movement-sensor name + alternates. Returns [] if nothing is connected or
  // no data is found.
  async function fetchTrackWindow(t0: Date, t1: Date): Promise<PositionPoint[]> {
    // The hot store only retains ~recent data; if the window's most-recent edge
    // is older than 2 days it won't be there, so query cold directly. For newer
    // windows query hot but fall back to cold if it comes back empty (the tail
    // of the window may already have aged out).
    const hot = t1.getTime() >= Date.now() - 2 * 24 * 3600 * 1000;
    return queryTrackWindow(t0, t1, { hot, coldFallback: true, bucketMinutes: 1 });
  }

  // Shared by fetchTrackWindow (Routes panel) and the historical date-range
  // view. Points keep the MQL bucket _id so the depth join can match them.
  async function queryTrackWindow(
    t0: Date,
    t1: Date,
    opts: {
      hot: boolean;
      coldFallback: boolean;
      bucketMinutes: number;
      // Collects query errors (the history view shows them instead of
      // a bare "no data").
      errors?: string[];
      // Skip the newest-first pre-sort: any fix in a bucket is fine for a
      // historical window, and sorting weeks of raw 1 Hz GPS in the cold
      // store is the expensive part of the query.
      anyFixPerBucket?: boolean;
      // Query only these sensors (the history view resolves the name once
      // up front instead of re-probing it for every day).
      names?: string[];
    }
  ): Promise<PositionPoint[]> {
    if (!globalCloudClient) return [];
    const names: string[] = opts.names ? [...opts.names] : [];
    if (!opts.names) names.push(...historyTrackSensorNames());
    const { hourExpr, minuteExpr } = bucketExprs(opts.bucketMinutes);
    for (const n of names) {
      let rows: any[] = [];
      try {
        const built = await buildTabularQuery(
          n,
          [
            ...(opts.anyFixPerBucket ? [] : [{ $sort: { time_received: -1 } }]),
            {
              $group: {
                _id: bucketIdConcat(minuteExpr, hourExpr),
                ts: { $min: "$time_received" },
                pos: { $first: "$data" },
              },
            },
            { $sort: { ts: 1 } },
          ],
          { methodName: "Position", startTime: t0, endTime: t1 }
        );
        rows = await runTabularQuery("trackWindow[" + n + "]", built.scope, built.query, {
          hot: opts.hot,
          coldFallback: opts.coldFallback,
          errors: opts.errors,
        });
      } catch (e) {
        console.log("queryTrackWindow failed for", n, e);
        continue;
      }
      if (rows.length === 0) continue;
      const points = rows
        .map((raw) => {
          let ts: Date | undefined;
          if (raw.ts instanceof Date) {
            ts = raw.ts;
          } else if (typeof raw.ts === "string") {
            const p = new Date(raw.ts);
            if (!Number.isNaN(p.getTime())) ts = p;
          } else if (typeof raw.ts === "number") {
            ts = new Date(raw.ts);
          }
          const coord = raw?.pos?.coordinate ?? raw?.pos?.position ?? raw?.pos;
          const lat = Number(coord?.latitude ?? coord?.lat);
          const lng = Number(coord?.longitude ?? coord?.lng);
          if (!Number.isFinite(lat) || !Number.isFinite(lng) || !ts) return null;
          return { _id: raw._id, lat, lng, ts } as PositionPoint;
        })
        .filter((p): p is PositionPoint => p !== null);
      if (points.length === 0) {
        // Rows came back but none parsed: report the shape so it can be fixed.
        const sample = JSON.stringify(rows[0]).slice(0, 400);
        console.log("queryTrackWindow: unparseable rows for", n, rows[0]);
        opts.errors?.push(
          n + ": " + rows.length + " rows but no lat/lng in them; first row " + sample
        );
        continue;
      }
      if (!globalConfig.movementSensorForQuery) globalConfig.movementSensorForQuery = n;
      return points;
    }
    return [];
  }

  // ---- Historical date-range view ----------------------------------------

  // Upper bounds on points per window. The track is drawn as one OL feature
  // per segment, so cap it near the live view's 7-day / 1-minute ceiling;
  // graphs are a few hundred px wide.
  const HISTORY_TRACK_POINTS = 10000;
  const HISTORY_GRAPH_BUCKETS = 200;
  // Server-side rollup floor: every history query groups to at least this
  // many minutes, so a cold scan returns ≤ 288 rows/day per series.
  const HISTORY_MIN_BUCKET_MIN = 5;

  let historyStartStr = $state(
    toLocalInput(globalData.historyRange?.start ?? new Date(Date.now() - 7 * 24 * 3600 * 1000))
  );
  let historyEndStr = $state(toLocalInput(globalData.historyRange?.end ?? new Date()));
  // Guards against an older load landing after a newer one.
  let historyLoadSeq = 0;

  function syncHistoryUrl(range: HistoryRange | null) {
    var url = new URL(window.location.href);
    writeRangeParams(url.searchParams, range);
    window.history.replaceState({}, "", url);
  }

  function applyHistoryRange() {
    const start = fromLocalInput(historyStartStr);
    const end = fromLocalInput(historyEndStr);
    const err = validateRange(start, end);
    if (err) {
      globalData.historyError = err;
      return;
    }
    globalData.historyRange = { start: start!, end: end! };
    syncHistoryUrl(globalData.historyRange);
    loadHistoryRange();
  }

  function exitHistoryRange() {
    historyLoadSeq++;
    globalData.historyRange = null;
    globalData.historyLoading = false;
    globalData.historyError = null;
    syncHistoryUrl(null);
    // Let the live polls repopulate everything on their next tick.
    globalData.posHistory = [];
    globalData.posHistoryLastCheck = 0;
    globalData.gaugesToHistorical = {};
    globalData.seaTempHistorical = null;
  }

  // Load the active range's track, depth, gauge and sea-temp history from the
  // cold store. Called on Apply and once the cloud client first connects when
  // the page opened with ?histStart/histEnd.
  // Movement sensors to try for a track, best guess first.
  // movementSensorName (the best-scored sensor) goes before the alternates,
  // which are in resource order: on cm40 that put mobile-gps, whose capture is
  // off, ahead of garmin and cost a whole wasted cold scan.
  function historyTrackSensorNames(): string[] {
    return [
      globalConfig.movementSensorForQuery,
      globalConfig.movementSensorName,
      ...globalConfig.movementSensorAlternates,
    ].filter((n, i, a) => n && a.indexOf(n) === i);
  }

  // Every gauge's history for one window in a single query (per data scope),
  // instead of one cold query per tank: cold queries cost roughly the same
  // however narrow they are, so fewer is what makes this faster.
  async function gaugesWindowMQL(
    gauges: string[],
    range: HistoryRange,
    bucketMinutes: number
  ): Promise<Record<string, any[]>> {
    const { hourExpr, minuteExpr } = bucketExprs(bucketMinutes);
    // Gauges on a remote part need that part's client + ids.
    const groups = new Map<string, { scope: any; leaves: Map<string, string> }>();
    for (const g of gauges) {
      const scope = await dataClientForComponent(g);
      const key = scope.orgId + "|" + scope.locationId + "|" + scope.robotId + "|" + scope.source;
      if (!groups.has(key)) groups.set(key, { scope, leaves: new Map() });
      groups.get(key)!.leaves.set(g.split(":").pop() || g, g);
    }
    const out: Record<string, any[]> = {};
    for (const { scope, leaves } of groups.values()) {
      const query = [
        {
          $match: {
            location_id: scope.locationId,
            robot_id: scope.robotId,
            component_name: { $in: [...leaves.keys()] },
            time_received: { $gte: range.start, $lte: range.end },
          },
        },
        {
          $group: {
            _id: { c: "$component_name", b: bucketIdConcat(minuteExpr, hourExpr) },
            ts: { $min: "$time_received" },
            min: { $min: "$data.readings.Level" },
            max: { $max: "$data.readings.Level" },
          },
        },
      ].map((st) => BSON.serialize(st));
      const rows = await runTabularQuery("gaugesWindow[" + leaves.size + "]", scope, query, {
        hot: false,
      });
      for (const r of rows) {
        const g = leaves.get(r?._id?.c);
        if (!g) continue;
        (out[g] ??= []).push({ _id: r._id.b, ts: r.ts, min: r.min, max: r.max });
      }
    }
    return out;
  }

  // Load the active range's track, depth, gauge and sea-temp history from the
  // cold store. Called on Apply and once the cloud client first connects when
  // the page opened with ?histStart/histEnd.
  //
  // Track first (the map is the point), then depth, all tanks in one query,
  // and sea temp, run histConcurrency at a time. The window can be cut into
  // ?histChunkHours pieces (default: whole window per query); every query is
  // logged with its window, row count and time so the knobs can be tuned.
  async function loadHistoryRange() {
    const range = globalData.historyRange;
    if (!range) return;
    if (!globalCloudClient) {
      // updateCloudDataAndLoop calls back in once the client exists.
      globalData.historyLoading = true;
      return;
    }
    const seq = ++historyLoadSeq;
    const stale = () => seq !== historyLoadSeq || globalData.historyRange !== range;
    globalData.historyLoading = true;
    globalData.historyError = null;
    globalData.historyProgress = null;
    globalData.posHistory = [];
    globalData.gaugesToHistorical = {};
    globalData.seaTempHistorical = null;

    const tuning = loadTuningFromParams(new URLSearchParams(window.location.search));
    const rangeMs = range.end.getTime() - range.start.getTime();
    const trackBucket = bucketMinutesFor(rangeMs, HISTORY_TRACK_POINTS, HISTORY_MIN_BUCKET_MIN);
    const graphBucket = bucketMinutesFor(rangeMs, HISTORY_GRAPH_BUCKETS, HISTORY_MIN_BUCKET_MIN);
    const chunks = timeChunks(range.start, range.end, tuning.chunkHours);
    const errors: string[] = [];
    const triedNames = historyTrackSensorNames();
    const gaugeNames = Object.keys(globalData.gauges);

    // Accumulators, keyed by bucket _id, so chunks merge cleanly.
    const trackById = new Map<string, PositionPoint>();
    const depthById: Record<string, number> = {};
    const gaugeRows: Record<string, any[]> = {};
    const seaTempById = new Map<string, any>();
    const publishTrack = () => {
      globalData.posHistory = [...trackById.values()]
        .map((p) =>
          p._id && depthById[p._id] !== undefined ? { ...p, depth: depthById[p._id] } : p
        )
        // Newest-first, like the live posHistory.
        .sort((a, b) => b.ts.getTime() - a.ts.getTime());
    };

    type Task = { kind: string; win: HistoryRange; run: () => Promise<number> };
    const winLabel = (d: HistoryRange) =>
      d.start.toISOString().slice(0, 16).replace("T", " ") +
      " → " +
      d.end.toISOString().slice(0, 16).replace("T", " ") +
      "Z";
    let done = 0;
    let total = 0;
    const runTasks = async (tasks: Task[]) => {
      total += tasks.length;
      globalData.historyProgress = { done, total };
      await runPool(
        tasks.map((t) => async () => {
          const t0 = performance.now();
          console.log("history: start " + t.kind + " " + winLabel(t.win));
          try {
            const n = await t.run();
            console.log(
              "history: done  " +
                t.kind +
                " " +
                winLabel(t.win) +
                " — " +
                n +
                " rows in " +
                Math.round(performance.now() - t0) +
                "ms"
            );
          } catch (e: any) {
            console.log(
              "history: FAIL  " +
                t.kind +
                " " +
                winLabel(t.win) +
                " after " +
                Math.round(performance.now() - t0) +
                "ms: " +
                (e?.message || String(e))
            );
            throw e;
          }
        }),
        tuning.concurrency,
        (i, r) => {
          if (stale()) return;
          if (r instanceof Error && tasks[i].kind.startsWith("track")) {
            errors.push(tasks[i].kind + ": " + r.message);
          }
          done++;
          globalData.historyProgress = { done, total };
        }
      );
    };
    const trackTasks = (n: string, hot: boolean): Task[] =>
      chunks.map((c) => ({
        kind: "track[" + n + (hot ? ",recent" : "") + "]",
        win: c,
        run: async () => {
          const pts = await queryTrackWindow(c.start, c.end, {
            hot,
            coldFallback: false,
            bucketMinutes: trackBucket,
            errors,
            anyFixPerBucket: true,
            names: [n],
          });
          if (stale()) return pts.length;
          for (const p of pts) trackById.set(p._id ?? String(p.ts.getTime()), p);
          publishTrack();
          return pts.length;
        },
      }));

    const loadT0 = performance.now();
    console.log(
      "history: " +
        formatRange(range) +
        " — " +
        chunks.length +
        " window(s) of " +
        (tuning.chunkHours || "all") +
        (tuning.chunkHours ? "h" : "") +
        ", " +
        tuning.concurrency +
        " at a time; sensors to try: " +
        (triedNames.join(", ") || "none") +
        "; track bucket " +
        trackBucket +
        " min, graph bucket " +
        graphBucket +
        " min" +
        " (tune with &histChunkHours=N&histConcurrency=N)"
    );

    try {
      // Phase 1: the track. First sensor (in preference order) with data
      // wins; if cold has nothing for any of them, try the recent store so
      // an empty cold store can be told apart from a broken query.
      let sensor: string | null = null;
      let hot = false;
      for (const useHot of [false, true]) {
        for (const n of triedNames) {
          await runTasks(trackTasks(n, useHot));
          if (stale()) return;
          if (trackById.size > 0) {
            sensor = n;
            hot = useHot;
            break;
          }
          if (errors.length > 0) break;
        }
        if (sensor || errors.length > 0) break;
      }
      if (trackById.size > 0) globalData.historyFitRequest++;

      // Phase 2: depth, tanks, sea temp, all through one pool.
      const rest: Task[] = [];
      for (const c of chunks) {
        if (sensor && globalConfig.depthSensorName) {
          rest.push({
            kind: "depth",
            win: c,
            run: async () => {
              const rows = await depthWindowMQL(c, trackBucket, hot);
              if (stale()) return rows.length;
              for (const r of rows) {
                if (typeof r.depth === "number") depthById[r._id] = r.depth * 3.28084; // feet
              }
              publishTrack();
              return rows.length;
            },
          });
        }
        if (gaugeNames.length > 0) {
          rest.push({
            kind: "tanks[" + gaugeNames.length + "]",
            win: c,
            run: async () => {
              const byGauge = await gaugesWindowMQL(gaugeNames, c, graphBucket);
              if (stale()) return 0;
              let n = 0;
              for (const g in byGauge) {
                n += byGauge[g].length;
                gaugeRows[g] = mergeGaugeRows((gaugeRows[g] ?? []).concat(byGauge[g]));
                globalData.gaugesToHistorical[g] = { ts: new Date(), data: gaugeRows[g] };
              }
              return n;
            },
          });
        }
        if (globalConfig.seatempSensorName) {
          rest.push({
            kind: "seatemp",
            win: c,
            run: async () => {
              const rows = await seaTempWindowMQL(c, graphBucket);
              if (stale()) return rows.length;
              for (const r of rows) if (!seaTempById.has(r._id)) seaTempById.set(r._id, r);
              globalData.seaTempHistorical = {
                ts: new Date(),
                data: [...seaTempById.values()].sort(
                  (a, b) => new Date(a.ts).getTime() - new Date(b.ts).getTime()
                ),
              };
              return rows.length;
            },
          });
        }
      }
      await runTasks(rest);
      if (stale()) return;
      console.log(
        "history: all " +
          total +
          " queries done in " +
          Math.round(performance.now() - loadT0) +
          "ms, " +
          trackById.size +
          " track points"
      );

      const count = trackById.size;
      if (hot && count > 0) {
        globalData.historyError =
          "The cold store returned no positions for this range; showing what the recent store still has (" +
          count +
          " points).";
      } else if (count === 0) {
        globalData.historyError =
          errors.length > 0
            ? "Cold-store track problem: " + errors.join("; ")
            : triedNames.length === 0
              ? "No GPS / movement sensor found on this machine yet, so there's nothing to query."
              : "No position data in the cold store for that range (looked for " +
                triedNames.join(", ") +
                ").";
      }
    } catch (e: any) {
      if (!stale()) globalData.historyError = e?.message || String(e);
    } finally {
      if (!stale()) {
        globalData.historyLoading = false;
        globalData.historyProgress = null;
      }
    }
  }

  function findComponentStatus(n) {
    for (var i = 0; i < globalData.machineStatus.resources.length; i++) {
      var x = globalData.machineStatus.resources[i];
      if (x.name.name == n) {
        return x.cloudMetadata;
      }
    }
    return null;
  }

  // Pull the remote-name prefix off a fully-qualified component name.
  // Viam exposes a remote's components as "<remote-name>:<component>",
  // so if the name contains a colon the segment before it is the
  // remote's name in the main part's `remotes` config block.
  function remoteNameFromComponent(componentName: string): string | null {
    var i = componentName.indexOf(":");
    return i > 0 ? componentName.substring(0, i) : null;
  }

  // The auth.entity for a Viam remote sits at remote.auth.entity (the
  // API-key ID) and the payload lives under remote.auth.credentials. In
  // this project's main part config the credentials are a *single*
  // object, not an array, so we accept either shape. The type is
  // typically "api-key"; we pass through whatever's stored.
  function extractRemoteCredential(remote: any): {
    type: string;
    payload: string;
    authEntity: string;
  } | null {
    if (!remote || !remote.auth) return null;
    var raw =
      (Array.isArray(remote.auth.credentials)
        ? remote.auth.credentials[0]
        : remote.auth.credentials) ?? null;
    if (!raw || !raw.payload) return null;
    return {
      type: raw.type || "api-key",
      payload: raw.payload,
      authEntity: remote.auth.entity || raw.authEntity || raw.entity || "",
    };
  }

  // Locate the remote entry that hosts components in the given
  // location. The remote's address embeds its location ID
  // ("<part-name>.<location-id>.viam.cloud") so matching by the
  // second dotted segment is the reliable correlation when component
  // names don't carry a "<remote>:" prefix.
  function findRemoteForLocation(locationId: string): any | null {
    var remotes = globalData.partConfig?.remotes;
    if (!Array.isArray(remotes)) return null;
    for (var r of remotes) {
      if (!r || !r.address || r.disabled) continue;
      var parts = String(r.address).split(".");
      if (parts.length >= 2 && parts[1] === locationId) return r;
    }
    return null;
  }

  // Build (or return a cached) ViamClient using credentials lifted from
  // a `remotes[]` entry. The remote section is the only place the main
  // app has the API key valid for the remote's org. Caches by the
  // remote's name so we don't spin up a new client every poll.
  async function getRemoteCloudClient(remote: any): Promise<VIAM.ViamClient | null> {
    var key = remote?.name || remote?.address;
    if (!key) return null;
    if (key in remoteCloudClients) return remoteCloudClients[key];
    var cred = extractRemoteCredential(remote);
    if (!cred) {
      console.log(
        "getRemoteCloudClient: no usable credential for remote",
        remote?.name,
        "auth shape:",
        remote?.auth
      );
      return null;
    }
    var promise = VIAM.createViamClient({
      serviceHost: "https://app.viam.com",
      credentials: {
        type: cred.type,
        payload: cred.payload,
        authEntity: cred.authEntity,
      },
    }).catch((e: any) => {
      console.log("getRemoteCloudClient: createViamClient failed for", remote?.name, e);
      delete remoteCloudClients[key];
      throw e;
    });
    remoteCloudClients[key] = promise;
    return promise;
  }

  // Resolve which DataClient + scoping IDs to use for a given
  // component's tabular-data query. For host-local components this is
  // just the global client with the host's IDs. For components on a
  // remote part, if we can build a client from the remote's
  // credentials we use that; otherwise we fall back to the global
  // client paired with the remote's IDs (works iff the host's API key
  // can read the remote's org, which is common for same-org setups).
  async function dataClientForComponent(componentName: string): Promise<{
    dc: any;
    orgId: string;
    locationId: string;
    robotId: string;
    source: "host" | "remote" | "host-fallback-remote";
  }> {
    var hostScope = {
      dc: globalCloudClient.dataClient,
      orgId: globalClientCloudMetaData.primaryOrgId,
      locationId: globalClientCloudMetaData.locationId,
      robotId: globalClientCloudMetaData.machineId,
      source: "host" as const,
    };
    var compStatus = findComponentStatus(componentName);
    if (!compStatus) return hostScope;
    var isOnRemote =
      compStatus.machineId !== globalClientCloudMetaData.machineId ||
      compStatus.locationId !== globalClientCloudMetaData.locationId;
    if (!isOnRemote) return hostScope;
    // Try the colon-prefix path first (explicit "<remote>:<name>"),
    // then fall back to matching by location-id embedded in the
    // remote's address (handles the flat-name case where the host
    // exposes the remote's components without the prefix).
    var remote: any = null;
    var remoteName = remoteNameFromComponent(componentName);
    if (remoteName) {
      var remotes = globalData.partConfig?.remotes;
      if (Array.isArray(remotes)) {
        remote = remotes.find((r: any) => r && r.name === remoteName) || null;
      }
    }
    if (!remote) {
      remote = findRemoteForLocation(compStatus.locationId);
    }
    if (remote) {
      try {
        var rc = await getRemoteCloudClient(remote);
        if (rc) {
          return {
            dc: rc.dataClient,
            orgId: compStatus.primaryOrgId,
            locationId: compStatus.locationId,
            robotId: compStatus.machineId,
            source: "remote",
          };
        }
      } catch {
        // already logged inside getRemoteCloudClient
      }
    }
    return {
      dc: globalCloudClient.dataClient,
      orgId: compStatus.primaryOrgId,
      locationId: compStatus.locationId,
      robotId: compStatus.machineId,
      source: "host-fallback-remote",
    };
  }

  async function positionHistoryMQLNamed(_dc, startTime, n) {
    var built = await buildTabularQuery(
      n,
      [
        { $sort: { time_received: -1 } },
        {
          $group: {
            _id: bucketIdConcat(),
            ts: { $min: "$time_received" },
            pos: { $first: "$data" },
          },
        },
        { $sort: { ts: -1 } },
      ],
      { methodName: "Position", startTime }
    );
    return runTabularQuery("position[" + n + "]", built.scope, built.query);
  }

  async function depthHistoryMQL(_dc, startTime) {
    var built = await buildTabularQuery(
      globalConfig.depthSensorName,
      [
        { $sort: { time_received: -1 } },
        {
          $group: {
            _id: bucketIdConcat(),
            ts: { $min: "$time_received" },
            depth: { $first: "$data.readings.Depth" },
          },
        },
        { $sort: { ts: -1 } },
      ],
      { startTime }
    );
    // Hot store only — this runs on the position-history poll path, and
    // cold queries are far too slow for it.
    return runTabularQuery("depth", built.scope, built.query);
  }

  // Depth for a historical window, bucketed like the track so the two join
  // on _id. Cold store only (see loadHistoryRange).
  async function depthWindowMQL(range: HistoryRange, bucketMinutes: number, hot = false) {
    const { hourExpr, minuteExpr } = bucketExprs(bucketMinutes);
    var built = await buildTabularQuery(
      globalConfig.depthSensorName,
      [
        { $sort: { time_received: -1 } },
        {
          $group: {
            _id: bucketIdConcat(minuteExpr, hourExpr),
            ts: { $min: "$time_received" },
            depth: { $first: "$data.readings.Depth" },
          },
        },
      ],
      { startTime: range.start, endTime: range.end }
    );
    return runTabularQuery("depthWindow", built.scope, built.query, { hot });
  }

  // Sea temp for a historical window, same row shape as seaTempHistoryMQL.
  async function seaTempWindowMQL(range: HistoryRange, bucketMinutes: number) {
    const { hourExpr, minuteExpr } = bucketExprs(bucketMinutes);
    var built = await buildTabularQuery(
      globalConfig.seatempSensorName,
      [
        {
          $group: {
            _id: bucketIdConcat(minuteExpr, hourExpr),
            ts: { $min: "$time_received" },
            tempC: { $avg: "$data.readings.Temperature" },
          },
        },
        { $sort: { ts: 1 } },
      ],
      { startTime: range.start, endTime: range.end }
    );
    var data = await runTabularQuery("seatempWindow", built.scope, built.query, { hot: false });
    return data
      .filter((d) => typeof d.tempC === "number" && !isNaN(d.tempC))
      .map((d) => ({ _id: d._id, ts: d.ts, temp: 32 + d.tempC * 1.8 }));
  }

  // 24h history at 15-min resolution → 96 points. Returns rows of
  // {_id, ts, temp} where temp is degrees Fahrenheit, matching the
  // unit used for the live readout. Hot is tried first; cold is the
  // documented home for these readings on most deployments, so the
  // fallback is on by default.
  async function seaTempHistoryMQL(_dc, startTime) {
    if (!globalConfig.seatempSensorName) return [];
    var minuteExpr = {
      $toString: {
        $multiply: [15, { $floor: { $divide: [{ $minute: "$time_received" }, 15] } }],
      },
    };
    var built = await buildTabularQuery(
      globalConfig.seatempSensorName,
      [
        {
          $group: {
            _id: bucketIdConcat(minuteExpr),
            ts: { $min: "$time_received" },
            // Average within each 15-min bucket so one noisy reading
            // doesn't spike the line. Convert from Celsius to
            // Fahrenheit outside the query.
            tempC: { $avg: "$data.readings.Temperature" },
          },
        },
        { $sort: { ts: -1 } },
        { $limit: 24 * 4 },
        { $sort: { ts: 1 } },
      ],
      { startTime }
    );
    var data = await runTabularQuery("seatemp", built.scope, built.query, {
      coldFallback: true,
    });
    return data
      .filter((d) => typeof d.tempC === "number" && !isNaN(d.tempC))
      .map((d) => ({ _id: d._id, ts: d.ts, temp: 32 + d.tempC * 1.8 }));
  }

  async function updatePositionHistory(dc, robotName, startTime) {
    if (!globalConfig.movementSensorName) {
      return;
    }
    var timeSince = new Date() - globalData.posHistoryLastCheck;
    if (timeSince < 120 * 1000) {
      return;
    }
    // Stamp before the awaits, not after: updateGaugeGraphs fires this
    // every poll tick without awaiting it, so a slow fetch would
    // otherwise let overlapping ticks pile up duplicate queries.
    globalData.posHistoryLastCheck = new Date();

    // HACK HACK
    const urlParams = new URLSearchParams(window.location.search);
    var data = [];
    if (
      urlParams.get("host") == "boat-main.0pdb3dyxqg.viam.cloud" &&
      urlParams.get("authEntity")[0] == "a"
    ) {
      var foo = await fetch(
        "https://us-central1-eliothorowitz.cloudfunctions.net/albertboat?d=" + startTime,
        { method: "GET" }
      );
      var text = await foo.text();
      if (!text) {
        return;
      }
      var bar = JSON.parse(text);
      data = bar.data;
    } else {
      data = await positionHistoryMQL(dc, startTime);
    }

    data = data.map((raw) => {
      // raw.ts comes from the MQL `$min: "$time_received"` aggregation. BSON
      // deserialization typically returns a Date; the legacy albertboat fetch
      // path can return a string. Normalise here so renderHistoricalTrack
      // gets a Date and can do its realtime/historical hand-off correctly.
      var ts: Date | undefined;
      if (raw.ts instanceof Date) {
        ts = raw.ts;
      } else if (typeof raw.ts === "string") {
        const parsed = new Date(raw.ts);
        if (!Number.isNaN(parsed.getTime())) ts = parsed;
      } else if (typeof raw.ts === "number") {
        ts = new Date(raw.ts);
      }
      var point: any = {
        // Kept for the depth join below — depth rows bucket on the same
        // MQL _id as position rows.
        _id: raw._id,
        lat: raw.pos.coordinate.latitude,
        lng: raw.pos.coordinate.longitude,
        ts,
      };
      return point;
    });

    // Limit position history to 7 days (prevents unbounded memory growth)
    const MAX_HISTORY_POINTS = 7 * 24 * 60; // 7 days * 24 hours * 60 minutes = 10,080 points
    if (data.length > MAX_HISTORY_POINTS) {
      data = data.slice(-MAX_HISTORY_POINTS);
    }

    // A history range was applied while this live fetch was in flight.
    if (globalData.historyRange) return;

    // Publish the track before the depth join so the line shows even if
    // the depth query is slow or fails.
    globalData.posHistory = data;

    // Depth history — colors the track when the depth toggle is on, and
    // feeds the track hover tooltip either way.
    if (globalConfig.depthSensorName != "") {
      try {
        var depthData = await depthHistoryMQL(dc, startTime);
        if (depthData.length > 0) {
          var depthLookup = {};
          depthData.forEach((d) => {
            depthLookup[d._id] = d.depth * 3.28084; // convert to feet
          });
          if (globalData.historyRange) return;
          globalData.posHistory = data.map((p) =>
            p._id && depthLookup[p._id] !== undefined ? { ...p, depth: depthLookup[p._id] } : p
          );
        }
      } catch (e) {
        console.log("failed to get depth history", e);
      }
    }
  }

  async function updateGaugeGraphs(dc, robotName) {
    // A historical date range owns the track and graphs until the user goes
    // back to live; loadHistoryRange fills them once.
    if (globalData.historyRange) return;

    var positionStartTime = new Date(new Date() - 86400 * 1000);
    updatePositionHistory(dc, robotName, positionStartTime);

    var gaugeWindowMs = globalData.shortGraphRange ? 4 * 3600 * 1000 : 86400 * 1000;
    var gaugeStartTime = new Date(new Date() - gaugeWindowMs);

    for (var g in globalData.gauges) {
      var h = globalData.gaugesToHistorical[g];
      if (h && new Date() - h.ts < 60000) {
        continue;
      }

      var timeStart = new Date();
      var data = await getDataViaMQL(dc, g, gaugeStartTime, globalData.shortGraphRange);
      var getDataTime = new Date().getTime() - timeStart.getTime();

      console.log(
        "time to get graph data for " +
          g +
          " took " +
          getDataTime +
          " and had " +
          data.length +
          " points"
      );

      if (globalData.historyRange) return;
      h = { ts: new Date(), data: data };
      globalData.gaugesToHistorical[g] = h;
    }

    // Sea-temp history piggybacks on the gauge poll cycle (same 60s
    // dedupe + same window). Skip when no sensor is configured or the
    // last fetch is fresh enough.
    if (globalConfig.seatempSensorName) {
      var st = globalData.seaTempHistorical;
      if (!st || new Date() - st.ts >= 60000) {
        var seaTempData = await seaTempHistoryMQL(dc, gaugeStartTime);
        if (globalData.historyRange) return;
        globalData.seaTempHistorical = { ts: new Date(), data: seaTempData };
      }
    }
  }

  function toggleShortGraphRange() {
    globalData.shortGraphRange = !globalData.shortGraphRange;
    var url = new URL(window.location.href);
    if (globalData.shortGraphRange) {
      url.searchParams.set("shortGraph", "1");
    } else {
      url.searchParams.delete("shortGraph");
    }
    window.history.replaceState({}, "", url);
    if (!globalData.historyRange) globalData.gaugesToHistorical = {};
  }

  async function connect(): VIAM.RobotClient {
    const [host, credential] = getHostAndCredentials();

    var c = await VIAM.createRobotClient({
      host,
      credentials: credential,
      signalingAddress: "https://app.viam.com:443",

      // optional: configure reconnection options
      reconnectMaxAttempts: 20,
      reconnectMaxWait: 5000,
    });

    globalData.status = "Connected";

    globalLogger.info("connected!");

    c.on("disconnected", disconnected);
    c.on("reconnected", reconnected);

    globalClientCloudMetaData = await c.getCloudMetadata();
    console.log(globalClientCloudMetaData);

    // Update page title with hostname
    document.title = `${host.split(".")[0]} - Viam Chartplotter`;

    return c;
  }

  async function disconnected(_event) {
    globalData.status = "Disconnected";
    globalLogger.warn("The robot has been disconnected. Trying reconnect...");
  }

  async function reconnected(_event) {
    globalData.status = "Connected";
    globalLogger.warn("The robot has been reconnected. Work can be continued.");
  }

  // chartOnly: chart-extended (kiosk) mode — no robot/boat to connect to, so
  // show only the chart. True when the chartplotter config sets chart_only
  // (surfaced via /app-config) OR when there's no host to connect to at all
  // (so we never spam blank-host connects). When on we skip the Viam connection
  // loop entirely and hide the boat data panel + map controls.
  let chartOnly = $state(false);

  async function resolveChartOnly(): Promise<boolean> {
    const [host] = getHostAndCredentials();
    let flag = false;
    try {
      const resp = await fetch("/app-config");
      if (resp.ok) {
        const cfg = await resp.json();
        flag = !!(cfg && cfg.chartOnly);
      }
    } catch {
      // no /app-config — fall through to the no-host check
    }
    return flag || !host || host === "";
  }

  async function start() {
    try {
      chartOnly = await resolveChartOnly();
      if (chartOnly) {
        // No robot to talk to: skip the connect loop (no blank-host attempts),
        // hide the data panel, and let the map run as a standalone chart viewer.
        globalData.hideDataPanel = true;
        globalData.status = "Chart only";
        return {};
      }
      updateAndLoop();
      return {};
    } catch (error) {
      errorHandler(error);
      console.log(error.stack);
    }
  }

  function syncFromHash() {
    globalData.showYachtDetails = window.location.hash === "#yacht-details";
  }

  onMount(() => {
    start();
    checkServerVersion();
    window.addEventListener("keydown", handleKeydown);
    window.addEventListener("hashchange", syncFromHash);
    syncFromHash();
  });

  onDestroy(() => {
    // Clear timeout loops to prevent memory leaks
    if (updateLoopTimeout !== undefined) {
      clearTimeout(updateLoopTimeout);
    }
    if (cloudLoopTimeout !== undefined) {
      clearTimeout(cloudLoopTimeout);
    }
    if (versionLoopTimeout !== undefined) {
      clearTimeout(versionLoopTimeout);
    }

    // Revoke all blob URLs to free memory
    Object.values(cameraBlobUrls).forEach((url) => {
      URL.revokeObjectURL(url);
    });
    cameraBlobUrls = {};

    // Clear enlarged image interval
    if (enlargedImageInterval) {
      clearInterval(enlargedImageInterval);
      enlargedImageInterval = null;
    }

    // Remove keydown event listener
    window.removeEventListener("keydown", handleKeydown);
    window.removeEventListener("hashchange", syncFromHash);

    // Disconnect client event listeners if present
    if (globalClient) {
      try {
        // Remove any event listeners attached to the client
        globalClient.removeAllListeners?.();
      } catch (e) {
        console.log("Error cleaning up client:", e);
      }
    }
  });

  function dicToArray(d, sortFunction) {
    var names = Object.keys(d);
    if (sortFunction) {
      names = sortFunction(names);
    } else {
      names.sort();
    }

    var a = [];

    for (var i = 0; i < names.length; i++) {
      var n = names[i];
      a.push([n, d[n]]);
    }
    return a;
  }

  // Reorganize the flat gauges dict into a sequence that puts each
  // `<type>-All` aggregate row at the bottom of its type group, marks
  // the sibling non-aggregate rows as "compact" so they render at a
  // smaller scale, and falls back to plain rendering when a type has
  // no aggregate (or has only the aggregate, with no siblings to roll
  // up). Cross-type order is alphabetical-by-type — within a type the
  // existing tankSort hints (fwd / mid / aft / main) still apply.
  function organizeGauges(gauges) {
    var byType = {};
    for (var k of Object.keys(gauges)) {
      var v = gauges[k];
      // Skip sensors that match the fuel/freshwater name filter but aren't
      // tank-level readings (e.g. "freshwater-relay"). Tank rows read
      // value.Level/value.Capacity and call .toFixed on them, so a relay
      // whose readings lack a numeric Level would throw and blank the app.
      if (!v || typeof v.Level !== "number") continue;
      var type = (v && v.Type) || "Other";
      if (!byType[type]) byType[type] = { items: [] };
      if (/-all$/i.test(k)) {
        byType[type].agg = { key: k, value: v };
      } else {
        byType[type].items.push({ key: k, value: v });
      }
    }
    var result = [];
    for (var t of Object.keys(byType).sort()) {
      var g = byType[t];
      var aggActive = !!g.agg && g.items.length > 0;
      var sortedNames = tankSort(g.items.map((x) => x.key));
      for (var name of sortedNames) {
        var item = g.items.find((x) => x.key === name);
        result.push({
          key: item.key,
          value: item.value,
          isAggregate: false,
          isCompact: aggActive,
        });
      }
      if (g.agg) {
        result.push({
          key: g.agg.key,
          value: g.agg.value,
          isAggregate: aggActive,
          isCompact: false,
        });
      }
    }
    return result;
  }

  function gauageHistoricalToLinkedChart(data) {
    var res = {};
    for (var d in data.data) {
      var dd = data.data[d];
      res[dd._id] = Math.floor(dd.min);
    }
    return res;
  }

  // Sea-temp variant: keeps one decimal of precision (water temperature
  // typically varies in fractions of a degree, and floor-ing would
  // erase the visible detail in the sparkline).
  function seaTempToLinkedChart(data) {
    var res = {};
    for (var d in data.data) {
      var dd = data.data[d];
      res[dd._id] = Math.round(dd.temp * 10) / 10;
    }
    return res;
  }

  // Per-tank hover state, populated from LinkedChart's `hover` event.
  // Stored as a record so each tank row owns its own readout
  // independently — peer-hover is per-row, but the captured value/ts
  // needs to live somewhere reactive.
  let tankHover = $state<Record<string, { value: number; ts: Date } | null>>({});

  // Live level samples per tank (last ~10 min) for the fill/burn rate line.
  // Separate from gaugesToHistorical, whose 1-min/15-min min-buckets are too
  // coarse for a 5-minute trend. Rules: src/lib/fuelRate.ts (mobile port).
  let tankSeries = $state<Record<string, LevelSample[]>>({});

  function clockTime(ms: number): string {
    return new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  }

  // Map a tank's historical _id (formatted bucket label like "26-5-11
  // 14:30") back to the bucket's start timestamp, so the hover handler
  // can show how long ago the reading was without round-tripping the
  // _id through Date.parse.
  function gaugeHistoricalTsByKey(historical: { data: any[] }): Record<string, Date> {
    const map: Record<string, Date> = {};
    for (const d of historical.data) {
      map[d._id] = d.ts instanceof Date ? d.ts : new Date(d.ts);
    }
    return map;
  }

  // Compact "X ago" formatter for the tank hover popup. Bucket sizes
  // are 1-min (short range) or 15-min (24h range), so seconds aren't
  // useful — start at minutes.
  function formatAgo(ts: Date): string {
    const ms = Date.now() - ts.getTime();
    const minutes = Math.max(0, Math.round(ms / 60000));
    if (minutes < 1) return "just now";
    if (minutes < 60) return `${minutes}m ago`;
    const hours = Math.round(minutes / 60);
    if (hours < 24) return `${hours}h ago`;
    const days = Math.round(hours / 24);
    return `${days}d ago`;
  }

  // The nav service's open goal as a route (see lib/navRoute.ts): the reached
  // prefix is kept so edits can re-send it. globalData.navWaypoints mirrors
  // its remaining waypoints for the map.
  let navActive: ActiveRoute | null = null;

  function applyNavStatus(status: VIAM.Status | undefined) {
    navActive = activeRouteFromGoal(status?.goal);
    globalData.navWaypoints = navActive ? navActive.remaining : [];
    globalData.navState = navActive ? (navActive.suspended ? "suspended" : "active") : null;
    const progress = navActive && !navActive.suspended ? status?.goal?.progress : undefined;
    globalData.navDistanceRemainingM = progress ? progress.distanceRemainingM : null;
  }

  // Pause keeps the goal (cursor, reached waypoints) so Resume picks it up.
  async function pauseNavRoute() {
    const nav = navClient();
    if (!nav) return;
    try {
      applyNavStatus(await nav.suspend("paused from chartplotter"));
    } catch (e) {
      errorHandler(e, "suspend");
    }
  }

  async function resumeNavRoute() {
    const nav = navClient();
    if (!nav) return;
    try {
      applyNavStatus(await nav.resume());
    } catch (e) {
      errorHandler(e, "resume");
    }
  }

  function baseClient(): VIAM.BaseClient | null {
    if (!globalClient || !globalConfig.baseName) return null;
    return new VIAM.BaseClient(globalClient, globalConfig.baseName);
  }

  function navClient(): VIAM.NavigationClient | null {
    if (!globalClient || !globalConfig.navServiceName) return null;
    return new VIAM.NavigationClient(globalClient, globalConfig.navServiceName);
  }

  // Apply an edit: the navigation API has no per-waypoint calls, so the whole
  // route is re-sent (or canceled when empty). The returned status is the new
  // truth, ids included, so no optimistic placeholders are needed.
  async function setNavRemaining(remaining: LatLng[], what: string) {
    const nav = navClient();
    if (!nav) return;
    const update = routeUpdate(navActive, remaining);
    try {
      const status =
        update.kind === "cancel"
          ? await nav.cancel()
          : await nav.navigateRoute({
              waypoints: update.waypoints.map(latLngWaypoint),
              startIndex: update.startIndex,
            });
      applyNavStatus(status);
    } catch (e) {
      errorHandler(e, what);
    }
  }

  async function addNavWaypoint(lat: number, lng: number) {
    if (!navClient()) {
      globalLogger.warn("no navigation service configured; cannot add waypoint");
      return;
    }
    await setNavRemaining(withAppended(navActive?.remaining ?? [], { lat, lng }), "addWaypoint");
  }

  async function insertNavWaypoint(beforeId: string, lat: number, lng: number) {
    await setNavRemaining(
      withInserted(navActive?.remaining ?? [], beforeId, { lat, lng }),
      "insertWaypoint"
    );
  }

  async function moveNavWaypoint(id: string, lat: number, lng: number) {
    if (!id || !navActive) return;
    await setNavRemaining(withMoved(navActive.remaining, id, { lat, lng }), "moveWaypoint");
  }

  async function removeNavWaypoint(id: string) {
    if (!id || !navActive) return;
    await setNavRemaining(withRemoved(navActive.remaining, id), "removeWaypoint");
  }

  async function clearNavWaypoints() {
    const nav = navClient();
    if (!nav) return;
    // Snap the local state immediately so the UI feels responsive.
    globalData.navWaypoints = [];
    try {
      applyNavStatus(await nav.cancel());
    } catch (e) {
      errorHandler(e, "cancel");
    }
  }

  // Load a route into the nav service as a new route goal. A saved route goes
  // by id (the service resolves it, and reports its name back); a reversed or
  // auto-planned one goes inline.
  async function loadNavRoute(waypoints: { lat: number; lng: number }[], routeId?: string) {
    const nav = navClient();
    if (!nav) return;
    // A suspended goal must be canceled before a new one can start.
    if (navActive?.suspended) await nav.cancel();
    applyNavStatus(
      await (routeId
        ? nav.navigateRoute({ routeName: routeId })
        : nav.navigateRoute({ waypoints: waypoints.map(latLngWaypoint) }))
    );
  }

  // One-shot "click the map to choose a position", used by the Routes panel to
  // set an auto-route start or destination. The panel hands us a handler; the
  // next map click calls it and disarms. Storing the handler here (rather than
  // a mode enum) keeps the panel free to say what the point is for.
  let mapPickHandler = $state<((p: { lat: number; lng: number }) => void) | null>(null);

  function requestMapPick(handler: (p: { lat: number; lng: number }) => void) {
    mapPickHandler = handler;
  }

  function cancelMapPick() {
    mapPickHandler = null;
  }

  function handleMapPick(lat: number, lng: number) {
    const handler = mapPickHandler;
    mapPickHandler = null; // one-shot: disarm before running the handler
    handler?.({ lat, lng });
  }

  async function anchorCommand(cmd: Record<string, any>) {
    if (!globalClient) throw new Error("Not connected to the boat.");
    const r = await new VIAM.GenericComponentClient(
      globalClient,
      globalConfig.anchorAlarmName
    ).doCommand(VIAM.Struct.fromJson(cmd));
    anchorStatus = parseAnchorReadings(r);
  }

  function seakeeper(name, value) {
    var cmd = {};
    cmd[name] = value;
    console.log("sending to: " + globalConfig.seakeeperSensorName);
    console.log(cmd);

    new VIAM.SensorClient(globalClient, globalConfig.seakeeperSensorName)
      .doCommand(VIAM.Struct.fromJson(cmd))
      .then((r) => {
        console.log(r);
      })
      .catch((e) => {
        errorHandler(e);
      });

    return true;
  }

  let enlargedImageInterval = null;

  function enlargeImage(cameraName) {
    const img = document.getElementById(cameraName);
    if (img && img.src) {
      globalData.enlargedImage = {
        name: cameraName,
        src: img.src,
      };
      if (enlargedImageInterval) clearInterval(enlargedImageInterval);
      enlargedImageInterval = setInterval(() => {
        const img = document.getElementById(cameraName);
        if (img && img.src && globalData.enlargedImage) {
          globalData.enlargedImage = {
            name: cameraName,
            src: img.src,
          };
        }
      }, 1000);
    }
  }

  function closeEnlargedImage() {
    if (enlargedImageInterval) {
      clearInterval(enlargedImageInterval);
      enlargedImageInterval = null;
    }
    globalData.enlargedImage = null;
  }

  function handleKeydown(event) {
    if (event.key === "Escape" && globalData.enlargedImage) {
      closeEnlargedImage();
    }
  }

  function toggleFullscreen() {
    if (!document.fullscreenElement) {
      document.documentElement.requestFullscreen().catch((e) => {
        errorHandler(e, "fullscreen");
      });
    } else {
      document.exitFullscreen();
    }
  }
</script>

{#if globalData.showYachtDetails}
  <div class="w-full min-h-dvh p-2 bg-black text-white">
    <a href="#dashboard" class="text-blue-400 hover:underline">← Back to Dashboard</a>
    <YachtDetails
      vicPowers={globalData.vicPowers}
      vicPowerNames={globalConfig.vicPowerNames}
      vicDoors={globalData.vicDoors}
    />
  </div>
{:else}
  {#snippet routesOverlay()}
    <RoutesPanel
      getRoutesApi={navClient}
      currentWaypoints={globalData.navWaypoints}
      positionHistory={globalData.posHistory}
      boatPosition={globalData.pos
        ? { lat: globalData.pos.getLat(), lng: globalData.pos.getLng() }
        : null}
      {fetchTrackWindow}
      onLoadRoute={loadNavRoute}
      onPreviewRoutes={(routes) => (routePreview = routes)}
      onRequestPick={requestMapPick}
      pickArmed={mapPickHandler !== null}
      onCancelPick={cancelMapPick}
    />
  {/snippet}

  {#snippet baseOverlay(close: () => void)}
    <BaseControl name={globalConfig.baseName} getBase={baseClient} onClose={close} />
  {/snippet}

  {#snippet anchorOverlay(close: () => void)}
    <AnchorPanel
      status={anchorStatus}
      send={anchorCommand}
      onRequestPick={requestMapPick}
      onCancelPick={cancelMapPick}
      onClose={close}
    />
  {/snippet}

  <main
    class="w-full lg:h-dvh p-2 grid grid-cols-1 lg:grid-cols-[1fr_1fr_1fr_22rem] grid-rows-3 lg:grid-rows-6 gap-2 bg-black"
  >
    <MarineMap
      myBoat={{
        name: "me",
        location: [globalData.pos.getLat(), globalData.pos.getLng()],
        speed: globalData.speed,
        heading:
          globalData.speed > 1 && globalData.cog != null ? globalData.cog : globalData.heading,
        route: globalData.route
          ? {
              destinationLongitude: globalData.route["Destination Longitude"],
              destinationLatitude: globalData.route["Destination Latitude"],
              distanceToWaypoint: globalData.route["Distance to Waypoint"],
              waypointClosingVelocity: globalData.route["Waypoint Closing Velocity"],
            }
          : undefined,
      }}
      zoomModifier={globalConfig.zoomModifier}
      boats={aisBoats}
      aircraft={globalData.aircraft}
      adsbConfigured={globalConfig.adsbSensorName !== ""}
      positionHistorical={globalData.posHistory}
      fitTrackRequest={globalData.historyFitRequest}
      {onBoatPopupOpen}
      bind:aisTracksNeeded={globalData.aisTracksNeeded}
      bind:depthColorTrack={globalData.showDepthOnTrack}
      depthSensorAvailable={globalConfig.depthSensorName !== ""}
      defaultAisVisible={false}
      fullWidth={globalData.hideDataPanel}
      {nightMode}
      {chartOnly}
      navWaypoints={globalData.navWaypoints}
      {routePreview}
      areas={areasWithFolders}
      leftOverlay={globalConfig.navServiceName ? routesOverlay : undefined}
      baseOverlay={globalConfig.baseName ? baseOverlay : undefined}
      anchorOverlay={globalConfig.anchorAlarmName ? anchorOverlay : undefined}
      {anchorStatus}
      pickPointActive={mapPickHandler !== null}
      onPickPoint={handleMapPick}
      onAddWaypoint={globalConfig.navServiceName ? addNavWaypoint : undefined}
      onMoveWaypoint={globalConfig.navServiceName ? moveNavWaypoint : undefined}
      onInsertWaypoint={globalConfig.navServiceName ? insertNavWaypoint : undefined}
      onRemoveWaypoint={globalConfig.navServiceName ? removeNavWaypoint : undefined}
      onClearWaypoints={globalConfig.navServiceName ? clearNavWaypoints : undefined}
      navState={globalData.navState}
      navDistanceRemainingM={globalData.navDistanceRemainingM}
      onPauseRoute={globalConfig.navServiceName ? pauseNavRoute : undefined}
      onResumeRoute={globalConfig.navServiceName ? resumeNavRoute : undefined}
      airstreamConfigured={globalConfig.airstreamName !== ""}
      webSendersConfigured={globalConfig.aisWebSenderNames.length > 0}
      onAirstreamBboxChange={globalConfig.airstreamName !== "" ? onAirstreamBboxChange : undefined}
      sog={globalConfig.movementSensorProps.linearVelocitySupported ? globalData.speed : null}
      hdg={globalConfig.movementSensorProps.compassHeadingSupported ? globalData.heading : null}
      cog={globalConfig.movementSensorProps.compassHeadingSupported ? globalData.cog : null}
      depth={globalConfig.depthSensorName !== "" ? globalData.depth : null}
    ></MarineMap>

    {#if !globalData.hideDataPanel}
      <aside
        class="lg:row-span-6 flex flex-col gap-4 border border-dark p-1 lg:pr-2 min-h-full text-white"
      >
        {#if globalData.status === "Connected"}
          <div class="flex gap-2 items-center w-full min-h-12 px-2 border border-success-medium">
            <svg class="w-4 h-4 text-success-dark" viewBox="0 0 24 24" aria-hidden="true">
              <path d={mdiBroadcast} fill-rule="evenodd" fill="currentColor" />
            </svg>
            <div class="text-sm text-success-dark">{globalData.status}</div>
          </div>
        {:else}
          <div class="flex gap-2 items-center w-full min-h-12 px-2 border border-info-medium">
            <svg class="w-4 h-4 text-info-dark" viewBox="0 0 24 24" aria-hidden="true">
              <path d={mdiBroadcastOff} fill-rule="evenodd" fill="currentColor" />
            </svg>
            <div class="text-sm text-info-dark">{globalData.status}</div>
          </div>
        {/if}

        <div id="navData" class="flex flex-col divide-y">
          <!-- SOG / Depth / Heading / COG render in the map's top-right
             overlay (MarineMap's data-panel). The "color track by
             depth" toggle moved into MarineMap's layers panel; depth
             history is fetched regardless so the track hover tooltip
             always has it. -->
          {#if globalData.route && globalData.route["Distance to Waypoint"] > 0}
            <div class="flex gap-2 p-2 text-lg">
              <div class="min-w-32">Next Waypoint</div>
              <div>
                <div class="font-bold">
                  {(globalData.route["Distance to Waypoint"] * 0.000539957).toFixed(2)} nm
                </div>
                <div class="font-bold">
                  {(
                    globalData.route["Distance to Waypoint"] /
                    globalData.route["Waypoint Closing Velocity"] /
                    60
                  ).toFixed(1)} minutes
                </div>
              </div>
            </div>
          {/if}

          {#if globalConfig.windSensorName != ""}
            <div class="flex gap-2 p-2 text-lg">
              <div class="min-w-32">Wind Direction</div>
              <div>
                <span class="font-bold">{globalData.windAngle.toFixed(0)}</span>
                <sup>degrees</sup>
              </div>
            </div>
            <div class="flex gap-2 p-2 text-lg">
              <div class="min-w-32">Wind Speed</div>
              <div>
                <span class="font-bold">{globalData.windSpeed.toFixed(1)}</span>
                <sup>kn</sup>
              </div>
            </div>
          {/if}

          {#if globalConfig.seatempSensorName != ""}
            <div class="p-2 text-lg">
              <div class="flex gap-2">
                <div class="min-w-32">Water Temp</div>
                <div>
                  <span class="font-bold">{globalData.temp.toFixed(2)}</span>
                  <sup>f</sup>
                </div>
              </div>
              {#if globalData.seaTempHistorical && globalData.seaTempHistorical.data.length >= 5}
                {@const stData = seaTempToLinkedChart(globalData.seaTempHistorical)}
                {@const stTsByKey = gaugeHistoricalTsByKey(globalData.seaTempHistorical)}
                <!-- Auto-fit the y-range to the actual reading window so a
                   small variation (~5°F) reads as a real curve rather
                   than a flat line near the chart's top. Pad ±0.5°F so
                   the line never touches the edges. -->
                {@const stValues = Object.values(stData) as number[]}
                {@const stLo = Math.floor(Math.min(...stValues) - 0.5)}
                {@const stHi = Math.ceil(Math.max(...stValues) + 0.5)}
                <!-- Enforce a minimum 10° vertical range so a nearly-flat
                   temperature trace isn't exaggerated by autoscaling. When
                   the data span is under 10°, center a 10° window on its
                   midpoint. -->
                {@const stMid = (stLo + stHi) / 2}
                {@const stMin = stHi - stLo < 10 ? stMid - 5 : stLo}
                {@const stMax = stHi - stLo < 10 ? stMid + 5 : stHi}
                {@const stViewWidth = Math.max(100, Object.keys(stData).length * 4 + 4)}
                <div class="relative mt-1">
                  <div
                    role="article"
                    tabindex="-1"
                    class="peer tank-chart bg-dark rounded hover:cursor-pointer overflow-hidden"
                  >
                    <LinkedChart
                      data={stData}
                      style="width: 100%;"
                      width={stViewWidth}
                      height={26}
                      type="line"
                      lineColor="#fb923c"
                      fill="#fb923c"
                      scaleMin={stMin}
                      scaleMax={stMax}
                      linked="seatemp"
                      uid="seatemp"
                      barMinWidth="3"
                      grow
                      dispatchEvents={true}
                      on:hover={(e) => {
                        const ts = stTsByKey[e.detail.key];
                        if (ts) {
                          tankHover["seatemp"] = { value: e.detail.value, ts };
                        }
                      }}
                      on:value-update={(e) => {
                        if (e.detail.value == null) tankHover["seatemp"] = null;
                      }}
                    />
                  </div>
                  {#if tankHover["seatemp"]}
                    <div
                      class="z-10 absolute -top-1 right-1 -translate-y-full flex items-baseline gap-1.5 px-2.5 py-1 rounded-md bg-black/85 text-white text-xs shadow-lg pointer-events-none whitespace-nowrap tabular-nums"
                    >
                      <span class="font-semibold text-amber-300"
                        >{tankHover["seatemp"]!.value.toFixed(1)}°F</span
                      >
                      <span class="text-gray-400">{formatAgo(tankHover["seatemp"]!.ts)}</span>
                    </div>
                  {/if}
                </div>
              {/if}
            </div>
          {/if}
          <div class="flex gap-2 p-2 text-lg">
            <div class="min-w-32">Location</div>
            <span><small>{globalData.posString}</small></span>
          </div>
          <!-- Heading / COG also moved to MarineMap's data panel — same
             reason as SOG / Depth above. -->
          {#if globalConfig.spotZeroFWSensorName != ""}
            <div class="flex gap-2 p-2 text-lg">
              <div class="min-w-32">SpotZero F/S</div>
              <div class="whitespace-nowrap">
                <span class="font-bold">{@html globalData.spotZeroFW.toFixed(2)}</span> /
                <span class="font-bold">{@html globalData.spotZeroSW.toFixed(2)}</span>
                gpm
              </div>
            </div>
          {/if}
          {#if globalConfig.seakeeperSensorName != ""}
            <div class="flex gap-2 p-2 text-lg">
              <div class="min-w-32">Seakeeper</div>
              <div class="whitespace-nowrap">
                <span class="font-bold">
                  {#if globalData.seakeeperData["power_enabled"] >= 1}
                    <button onclick={() => seakeeper("power", false)}>P</button>
                  {:else if globalData.seakeeperData["power_available"] >= 1}
                    <button onclick={() => seakeeper("power", true)}>p</button>
                  {/if}
                  {#if globalData.seakeeperData["stabilize_enabled"] >= 1}
                    <button onclick={() => seakeeper("enable", false)}>E</button>
                  {:else if globalData.seakeeperData["stabilize_available"] >= 1}
                    <button onclick={() => seakeeper("enable", true)}>e</button>
                  {/if}
                  {@html globalData.seakeeperData["progress_bar_percentage"].toFixed(2)}% ({globalData
                    .seakeeperData["flywheel_speed"]})
                </span>
              </div>
            </div>
          {/if}
          <div class="flex flex-col divide-y">
            {#each organizeGauges(globalData.gauges) as { key, value, isAggregate, isCompact }}
              {@const gallons = (value.Capacity * value.Level * 0.264172) / 100}
              {@const capacityGal = value.Capacity * 0.264172}
              {@const pct = value.Level}
              {@const levelClass =
                pct < 15 ? "text-red-400" : pct < 30 ? "text-amber-300" : "text-sky-300"}
              <!-- Display name: the aggregate row strips the "-All" suffix
                 since the visual treatment (border accent below + bold
                 name) already signals it's the rollup. -->
              {@const displayName = isAggregate ? key.replace(/-all$/i, "") : key}
              {@const rate = tankRateReport(tankSeries[key] ?? [], value.Level, value.Capacity)}
              <!-- Tank row: header line (name on the left, % + volume on the
                 right) above a full-width sparkline. Header columns are
                 fixed-width and right-aligned so the percent and volume
                 numbers stack at the same x across every row, regardless
                 of how long the tank name is. Sparkline gets the whole
                 panel width.
                 - isCompact: this row is one of N siblings of an
                   aggregate, so render it smaller to make the cluster
                   read like a sub-group.
                 - isAggregate: the "-All" rollup for this type — render
                   at full size with a stronger top border so it visually
                   anchors the bottom of the group. -->
              <section
                class="overflow-visible px-2"
                class:py-1.5={!isCompact}
                class:py-0.5={isCompact}
                class:tank-aggregate={isAggregate}
              >
                <div
                  class="flex items-baseline gap-3"
                  class:mb-1={!isCompact}
                  class:mb-0.5={isCompact}
                >
                  <h2
                    class="capitalize flex-1 truncate"
                    class:text-sm={!isCompact}
                    class:text-xs={isCompact}
                    class:font-medium={!isAggregate}
                    class:font-semibold={isAggregate}
                    class:text-gray-200={!isAggregate}
                    class:text-sky-200={isAggregate}
                  >
                    {displayName}
                  </h2>
                  <!-- Fill/burn rate: only shown past the 1 gal/min deadband,
                     so it's absent while the boat sits idle. -->
                  {#if rate}
                    <span
                      class="text-xs tabular-nums whitespace-nowrap"
                      class:text-sky-400={rate.filling}
                      class:text-orange-400={!rate.filling}
                      title={rate.filling
                        ? rate.to95Ms != null
                          ? `Filling ${rate.gpm.toFixed(1)} gal/min — 95% ≈ ${clockTime(Date.now() + rate.to95Ms)}`
                          : `Filling ${rate.gpm.toFixed(1)} gal/min`
                        : `Using ${rate.gpm.toFixed(1)} gal/min`}
                    >
                      {rate.filling ? "+" : "−"}{rate.gpm.toFixed(1)}<span class="text-gray-500"
                        >/min</span
                      >{#if rate.filling && rate.to95Ms != null}<span class="text-gray-400">
                          · 95% {formatRateDuration(rate.to95Ms)}</span
                        >{/if}
                    </span>
                  {/if}
                  <span
                    class={`font-bold tabular-nums w-12 text-right ${levelClass}`}
                    class:text-base={!isCompact}
                    class:text-sm={isCompact}>{pct.toFixed(0)}%</span
                  >
                  <span
                    class="text-gray-300 tabular-nums w-28 text-right"
                    class:text-sm={!isCompact}
                    class:text-xs={isCompact}
                  >
                    {gallons.toFixed(0)} / {capacityGal.toFixed(0)}
                    <span class="text-gray-500 text-xs">gal</span>
                  </span>
                </div>
                {#if globalData.gaugesToHistorical[key] && globalData.gaugesToHistorical[key].data.length >= 5}
                  {@const tankData = gauageHistoricalToLinkedChart(
                    globalData.gaugesToHistorical[key]
                  )}
                  {@const tsByKey = gaugeHistoricalTsByKey(globalData.gaugesToHistorical[key])}
                  <!-- viewBox width has to grow with bucket count or the
                     right-aligned bars overflow past x=0 and only the
                     tail fits in view. Each bucket needs at least
                     barMinWidth + gap = 4 units; +4 of slack keeps the
                     last bar clear of the right edge. The CSS
                     `width: 100%` still stretches the SVG to fill the
                     panel; this just changes the internal coordinate
                     scale so all data lands inside the viewBox. -->
                  {@const chartViewWidth = Math.max(100, Object.keys(tankData).length * 4 + 4)}
                  <div class="relative">
                    <div
                      role="article"
                      tabindex="-1"
                      class="peer tank-chart bg-dark rounded hover:cursor-pointer overflow-hidden"
                    >
                      <LinkedChart
                        data={tankData}
                        style="width: 100%;"
                        width={chartViewWidth}
                        height={isCompact ? 16 : 26}
                        type="line"
                        lineColor="#38bdf8"
                        fill="#38bdf8"
                        scaleMax={100}
                        linked={key}
                        uid={key}
                        barMinWidth="3"
                        grow
                        dispatchEvents={true}
                        on:hover={(e) => {
                          const ts = tsByKey[e.detail.key];
                          if (ts) {
                            tankHover[key] = { value: e.detail.value, ts };
                          }
                        }}
                        on:value-update={(e) => {
                          if (e.detail.value == null) tankHover[key] = null;
                        }}
                      />
                    </div>
                    <!-- Hover readout: floats above the chart's top-right.
                       Gated on tankHover[key] (populated by the chart's
                       hover event) instead of peer-hover so the contents
                       can never appear empty. z-10 keeps it above
                       sibling tank rows. -->
                    {#if tankHover[key]}
                      <div
                        class="z-10 absolute -top-1 right-1 -translate-y-full flex items-baseline gap-1.5 px-2.5 py-1 rounded-md bg-black/85 text-white text-xs shadow-lg pointer-events-none whitespace-nowrap tabular-nums"
                      >
                        <span class="font-semibold text-sky-300">{tankHover[key]!.value}%</span>
                        <span class="text-gray-400">{formatAgo(tankHover[key]!.ts)}</span>
                      </div>
                    {/if}
                  </div>
                {/if}
              </section>
            {/each}
          </div>
          {#if globalData.acPowerData}
            <div class="flex gap-2 p-2">
              <div class="min-w-32">AC Power</div>
              <div style="font-size:.7em;">
                <table class="text-white">
                  <tbody>
                    <tr>
                      <td></td>
                      <th>Voltage</th>
                      <th>Current</th>
                    </tr>
                    {#each dicToArray(globalData.acPowers) as [name, d]}
                      <tr>
                        <th>{name}</th>
                        <td>{d["Line-Neutral AC RMS Voltage"]}</td>
                        <td>{d["AC RMS Current"]}</td>
                      </tr>
                    {/each}
                    <tr>
                      <th>Ttl</th>
                      <td>{acPowerVoltAverage(globalData.acPowers).toFixed(0)}</td>
                      <td
                        >{acPowerAmpAt(
                          acPowerVoltAverage(globalData.acPowers),
                          globalData.acPowers
                        ).toFixed(0)}</td
                      >
                    </tr>
                    <tr>
                      <th>Ttl</th>
                      <td>{(2 * acPowerVoltAverage(globalData.acPowers)).toFixed(0)}</td>
                      <td
                        >{acPowerAmpAt(
                          2 * acPowerVoltAverage(globalData.acPowers),
                          globalData.acPowers
                        ).toFixed(0)}</td
                      >
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>
          {/if}
        </div>

        <div class="grow text-xs flex flex-col-reverse text-gray-500 text-right">
          {globalData.numUpdates}
        </div>
      </aside>
    {/if}

    {#if !globalData.hideDataPanel}
      <div class="h-[50dvh] lg:h-[auto] overflow-x-auto flex lg:col-span-3 border border-dark p-1">
        {#each globalData.cameraNames as name}
          <img
            id={name}
            class="w-full lg:w-[250px] cursor-pointer hover:opacity-80 transition-opacity"
            alt={name}
            onclick={() => enlargeImage(name)}
          />
        {/each}
      </div>
    {/if}

    <div class="flex flex-col gap-3 text-white text-sm">
      <div class="flex items-center gap-x-6 gap-y-1 flex-wrap">
        {#if globalConfig.vicPowerNames.length > 0}
          <a href="#yacht-details" class="text-blue-400 hover:underline">Yacht Details →</a>
        {/if}
        <label
          class="flex items-center gap-2 cursor-pointer"
          class:opacity-50={globalData.historyRange}
        >
          <input
            type="checkbox"
            checked={globalData.shortGraphRange}
            onchange={toggleShortGraphRange}
            disabled={!!globalData.historyRange}
          />
          <span>show last 4 hours in graphs</span>
        </label>
        {#if !chartOnly}
          <!-- Historical date range: track, depth and graphs for a past window,
               loaded from the cold store. One compact line. -->
          <form
            class="flex items-center gap-1.5 whitespace-nowrap text-xs"
            onsubmit={(e) => {
              e.preventDefault();
              applyHistoryRange();
            }}
          >
            <span class="text-gray-400">History</span>
            <input
              type="datetime-local"
              class="hist-input"
              aria-label="History start"
              bind:value={historyStartStr}
            />
            <span class="text-gray-500">–</span>
            <input
              type="datetime-local"
              class="hist-input"
              aria-label="History end"
              bind:value={historyEndStr}
            />
            <button
              type="submit"
              class="hist-btn border-gray-600 hover:bg-gray-700"
              disabled={globalData.historyLoading}
            >
              {globalData.historyLoading ? "Loading…" : "Load"}
            </button>
            {#if globalData.historyRange}
              <button
                type="button"
                class="hist-btn border-amber-600 text-amber-300 hover:bg-gray-700"
                onclick={exitHistoryRange}
              >
                Live
              </button>
            {/if}
            {#if globalData.historyError}
              <span class="text-red-400 truncate max-w-[24rem]" title={globalData.historyError}
                >{globalData.historyError}</span
              >
            {/if}
          </form>
        {/if}
      </div>
    </div>

    {#if globalData.historyRange && !chartOnly}
      <div
        class="fixed top-2 left-1/2 -translate-x-1/2 z-[10000] flex items-center gap-2 px-3 py-1 rounded text-sm bg-amber-900 bg-opacity-90 border border-amber-500 text-amber-100"
        role="status"
      >
        <span>
          History: {formatRange(globalData.historyRange)}
          {#if globalData.historyLoading}
            · loading from cold storage{globalData.historyProgress
              ? ` (${globalData.historyProgress.done}/${globalData.historyProgress.total})`
              : ""}… {globalData.posHistory.length} track points so far
          {:else}
            · {globalData.posHistory.length} track points
          {/if}
        </span>
        <button class="underline hover:text-white" onclick={exitHistoryRange}>Back to live</button>
      </div>
    {/if}

    {#if anchorStatus?.alarm}
      <div
        class="fixed top-12 left-1/2 -translate-x-1/2 z-[10000] px-4 py-2 rounded font-semibold bg-red-700 border border-red-300 text-white"
        role="alert"
      >
        {anchorAlarmText(anchorStatus)}
      </div>
    {/if}

    <button
      onclick={toggleFullscreen}
      class="fixed top-2 right-2 z-[10000] px-3 py-1 bg-black bg-opacity-60 border border-gray-500 hover:bg-gray-700 text-white rounded text-sm"
      title="Toggle fullscreen"
    >
      ⛶
    </button>

    <button
      onclick={toggleHideDataPanel}
      class="fixed top-2 right-12 z-[10000] px-3 py-1 bg-black bg-opacity-60 border border-gray-500 hover:bg-gray-700 text-white rounded text-sm"
      title={globalData.hideDataPanel ? "Show data panel" : "Hide data panel"}
    >
      {globalData.hideDataPanel ? "◀" : "▶"}
    </button>

    <button
      onclick={() => setNightMode(!nightMode)}
      class="fixed top-2 right-[5.5rem] z-[10000] px-3 py-1 bg-black bg-opacity-60 border {nightMode
        ? 'border-blue-400 text-blue-300'
        : 'border-gray-500 text-white'} hover:bg-gray-700 rounded text-sm"
      title="Night mode (inverts the chart; auto on 15 min after sunset, off 15 min before sunrise)"
    >
      ☾
    </button>

    {#if globalData.enlargedImage}
      <div
        class="fixed inset-0 bg-black bg-opacity-80 flex items-center justify-center z-[9999]"
        onclick={closeEnlargedImage}
      >
        <div
          class="relative w-[95vw] h-[95vh] flex items-center justify-center"
          onclick={(e) => e.stopPropagation()}
        >
          <button
            class="absolute top-2 right-2 z-10 flex h-10 w-10 items-center justify-center rounded-full bg-black bg-opacity-60 text-white text-2xl leading-none hover:bg-opacity-90 focus:outline-none focus:ring-2 focus:ring-white"
            onclick={closeEnlargedImage}
            aria-label="Close enlarged image"
            title="Close (Esc)"
          >
            ✕
          </button>
          <img
            src={globalData.enlargedImage.src}
            alt={globalData.enlargedImage.name}
            class="max-w-full max-h-full object-contain"
          />
          <div class="absolute bottom-0 left-0 bg-black bg-opacity-50 text-white px-2 py-1 text-sm">
            {globalData.enlargedImage.name}
          </div>
        </div>
      </div>
    {/if}
  </main>
{/if}

<style>
  /* svelte-tiny-linked-charts renders a 1px polyline for line charts and
     gives no stroke-width prop. Style it directly so the sparkline reads
     a bit bolder against the dark panel background. :global() is needed
     because the SVG is rendered inside the third-party component and
     wouldn't otherwise pick up our scoped styles. */
  .tank-chart :global(svg polyline) {
    stroke-width: 1.5;
    stroke-linejoin: round;
    stroke-linecap: round;
  }
  /* Smooth out the hover dot so it doesn't look pixel-y. */
  .tank-chart :global(svg circle) {
    transition: r 100ms ease-out;
  }

  /* Aggregate row ("X-All") sits at the bottom of its type cluster.
     A heavier top border + faint sky tint makes the rollup visually
     distinct from the compact siblings above it without needing a
     separate header element. */
  .tank-aggregate {
    border-top: 1px solid rgba(56, 189, 248, 0.35);
    background: rgba(56, 189, 248, 0.04);
  }
  /* Historical date-range picker: compact, dark, one line. */
  .hist-input {
    background: #1f2937;
    color: #e5e7eb;
    border: 1px solid #4b5563;
    border-radius: 0.25rem;
    padding: 0 0.25rem;
    height: 1.5rem;
    font-size: 0.75rem;
    color-scheme: dark;
  }
  .hist-btn {
    border-width: 1px;
    border-radius: 0.25rem;
    padding: 0 0.5rem;
    height: 1.5rem;
    line-height: 1.375rem;
  }
  .hist-btn:disabled {
    opacity: 0.5;
  }
</style>
