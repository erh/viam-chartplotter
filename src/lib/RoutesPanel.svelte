<script lang="ts">
  // Routes panel: list/load/save/delete routes stored in the Viam location
  // metadata via the nav service (its Route RPCs plus the routes_meta DoCommand;
  // see routeStore.ts and nav_routes.go), plus
  // capture the recorded track between two times as a new route. The nav API is
  // read lazily through a getter (the robot client is assigned asynchronously
  // and isn't a reactive prop), so the panel always sees the current value.
  import { onDestroy, tick } from "svelte";
  import type { PositionPoint } from "./BoatInfo";
  import { downloadGpx, parseGpx, type GpxImport } from "./gpx";
  import { simplifyTrack, pathLengthMeters, type LatLng } from "./simplify";
  import {
    planAutoRoute,
    optimizeRoute,
    routeCautions,
    metresToNm,
    type AutoRouteResult,
  } from "./autoRoute";
  import {
    listRoutes,
    createRoute,
    replaceRouteWaypoints,
    updateRoute,
    deleteRoute,
    sizeWarning,
    nextColor,
    type Route,
    type RoutesApi,
  } from "./routeStore";

  interface Props {
    getRoutesApi: () => RoutesApi | null;
    currentWaypoints: { id?: string; lat: number; lng: number }[];
    positionHistory: PositionPoint[];
    // The boat's current position, when known — the usual starting point for
    // an auto-route. Null in chart-only mode.
    boatPosition?: LatLng | null;
    // routeId, when given, is a saved route the nav service can load by id.
    onLoadRoute: (waypoints: LatLng[], routeId?: string) => Promise<void>;
    // Optional: pull the recorded track for an explicit [t0,t1] window straight
    // from tabular data (beyond the in-memory positionHistory). When absent the
    // track form falls back to filtering positionHistory.
    fetchTrackWindow?: (t0: Date, t1: Date) => Promise<PositionPoint[]>;
    // Optional: preview route geometry on the map. Pass the set of routes to
    // draw; an empty array clears the overlay.
    onPreviewRoutes?: (routes: { waypoints: LatLng[]; color?: string }[]) => void;
    // Optional: arm a one-shot "click the map to choose a position". The
    // handler fires once with the clicked point; the map disarms itself.
    onRequestPick?: (handler: (p: LatLng) => void) => void;
    // Whether a pick is currently armed (so the panel can show it and offer a
    // way out), and how to cancel one.
    pickArmed?: boolean;
    onCancelPick?: () => void;
  }

  let {
    getRoutesApi,
    currentWaypoints,
    positionHistory,
    boatPosition = null,
    fetchTrackWindow,
    onLoadRoute,
    onPreviewRoutes,
    onRequestPick,
    pickArmed = false,
    onCancelPick,
  }: Props = $props();

  const NM = 1852;

  let routes = $state<Route[]>([]);
  // Display order: alphabetical by name (case-insensitive), stable across loads.
  const sortedRoutes = $derived(
    [...routes].sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" }))
  );
  let loading = $state(false);
  let busy = $state(false);
  let error = $state<string | null>(null);
  let loaded = $state(false);

  // Inline forms.
  let saveCurrentOpen = $state(false);
  let saveCurrentName = $state("");
  let saveCurrentColor = $state("#ff8800");
  let renamingId = $state<string | null>(null);
  let renameValue = $state("");
  // The route whose options menu is expanded (also previewed on the map). Only
  // one is open at a time.
  let expandedId = $state<string | null>(null);
  // When on, every route is drawn on the map at once (so you see the ones in
  // the region you're looking at), instead of just the expanded one.
  let showAll = $state(false);

  // Auto-route form. The planner runs on the chart server (it needs the ENC
  // depth data); this is just the ask and the review of what came back.
  let autoFormOpen = $state(false);
  type EndpointMode = "boat" | "first" | "last" | "manual";
  let autoFrom = $state<EndpointMode>("boat");
  let autoTo = $state<EndpointMode>("last");
  let autoFromLat = $state("");
  let autoFromLng = $state("");
  let autoToLat = $state("");
  let autoToLng = $state("");
  // Blank means "use the boat's configured draft / ideal depth" — not zero.
  let autoSafeFt = $state("");
  let autoIdealFt = $state("");
  let autoAvoidRestricted = $state(false);
  let autoFollowMarkers = $state(false);
  // Which endpoint an armed map-pick will fill, so the panel can label it and
  // so a second click on the same button cancels rather than re-arms.
  let pickingFor = $state<"from" | "to" | null>(null);
  let autoPlanning = $state(false);
  let autoError = $state<string | null>(null);
  let autoResult = $state<AutoRouteResult | null>(null);
  let autoName = $state("");
  let autoColor = $state("#00c2ff");
  // Optimising keeps the operator's waypoints by default — one is usually
  // there for a reason the chart doesn't record.
  let autoKeepWaypoints = $state(true);
  // Set when the result came from optimising rather than planning, so the
  // summary can compare against the original route.
  let autoWasOptimize = $state(false);

  // Track-capture form.
  let trackFormOpen = $state(false);
  let t0Str = $state("");
  let t1Str = $state("");
  let granularity = $state(200);
  let trackName = $state("");
  let trackColor = $state("#ff8800");
  // Track fetched on demand for the chosen window (null = not fetched yet, so
  // the preview falls back to the in-memory positionHistory).
  let windowPoints = $state<PositionPoint[] | null>(null);
  let fetching = $state(false);
  let fetchError = $state<string | null>(null);

  // GPX import: what the picked file(s) contain, reviewed before anything is
  // saved. An empty list means no import is open.
  type ImportDraft = GpxImport & { selected: boolean; color: string };
  let importDrafts = $state<ImportDraft[]>([]);
  let importInput = $state<HTMLInputElement | null>(null);
  const importReady = $derived(importDrafts.filter((d) => d.selected && d.name.trim()));

  function routesAvailable(): boolean {
    return !!getRoutesApi();
  }

  // Push the right set of routes to the map: all of them when "show all" is on,
  // otherwise just the expanded one (or nothing). Re-run whenever the routes or
  // selection change so the overlay stays in sync.
  function applyMapPreview() {
    if (!onPreviewRoutes) return;
    if (showAll) {
      onPreviewRoutes(routes.map((r) => ({ waypoints: r.waypoints, color: r.color })));
    } else if (expandedId) {
      const r = routes.find((x) => x.id === expandedId);
      onPreviewRoutes(r ? [{ waypoints: r.waypoints, color: r.color }] : []);
    } else {
      onPreviewRoutes([]);
    }
  }

  // datetime-local <-> Date helpers (local time, no timezone suffix).
  function toLocalInput(d: Date): string {
    const pad = (n: number) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }
  function fromLocalInput(s: string): Date | null {
    if (!s) return null;
    const d = new Date(s);
    return isNaN(d.getTime()) ? null : d;
  }

  async function refresh() {
    const api = getRoutesApi();
    if (!api) {
      error = "Routes need a navigation-service connection.";
      return;
    }
    loading = true;
    error = null;
    try {
      routes = await listRoutes(api);
      loaded = true;
      applyMapPreview();
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      loading = false;
    }
  }

  async function withStore<T>(fn: (api: RoutesApi) => Promise<T>): Promise<T | undefined> {
    const api = getRoutesApi();
    if (!api) {
      error = "Routes need a navigation-service connection.";
      return undefined;
    }
    busy = true;
    error = null;
    try {
      const result = await fn(api);
      routes = await listRoutes(api);
      applyMapPreview();
      return result;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
      return undefined;
    } finally {
      busy = false;
    }
  }

  async function doLoad(route: Route, reverse = false) {
    // reverse = navigate the route the other way (last waypoint first).
    const waypoints = reverse ? [...route.waypoints].reverse() : route.waypoints;
    if (
      currentWaypoints.length > 0 &&
      !confirm(
        `Replace the current ${currentWaypoints.length} waypoint(s) with "${route.name}"${
          reverse ? " (reversed)" : ""
        }?`
      )
    ) {
      return;
    }
    busy = true;
    error = null;
    try {
      await onLoadRoute(waypoints, reverse ? undefined : route.id);
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      busy = false;
    }
  }

  function openSaveCurrent() {
    saveCurrentName = "";
    saveCurrentColor = nextColor(routes);
    saveCurrentOpen = true;
  }

  async function commitSaveCurrent() {
    const name = saveCurrentName.trim();
    if (!name) return;
    const waypoints = currentWaypoints.map((w) => ({ lat: w.lat, lng: w.lng }));
    await withStore((api) =>
      createRoute(api, { name, source: "manual", color: saveCurrentColor, waypoints })
    );
    saveCurrentOpen = false;
  }

  // Change an existing route's color (UpdateRoute carries it in extra). The
  // expanded preview re-renders in the new color.
  async function setColor(r: Route, color: string) {
    if (color === r.color) return;
    await withStore((api) => updateRoute(api, r.id, { color }));
  }

  function startRename(r: Route) {
    renamingId = r.id;
    renameValue = r.name;
  }
  async function commitRename(r: Route) {
    const name = renameValue.trim();
    if (name && name !== r.name) {
      await withStore((api) => updateRoute(api, r.id, { name }));
    }
    renamingId = null;
  }

  async function doDelete(r: Route) {
    if (!confirm(`Delete route "${r.name}"? This can't be undone.`)) return;
    if (expandedId === r.id) expandedId = null; // collapse the menu we're deleting
    await withStore((api) => deleteRoute(api, r.id)); // refresh re-applies the preview
  }

  // Overwrite a route's geometry with the current active waypoints, keeping its
  // id/name/etc.
  async function doReplaceWithCurrent(r: Route) {
    if (currentWaypoints.length < 2) {
      error = "Need at least 2 active waypoints to replace a route.";
      return;
    }
    if (
      !confirm(
        `Replace "${r.name}" (${r.stats?.count ?? r.waypoints.length} pts) with the current ${currentWaypoints.length} waypoint(s)?`
      )
    ) {
      return;
    }
    await withStore((api) =>
      replaceRouteWaypoints(
        api,
        r.id,
        currentWaypoints.map((w) => ({ lat: w.lat, lng: w.lng }))
      )
    );
  }

  // Clicking a route expands its options menu and previews it on the map;
  // clicking it again collapses. Only one route is open at a time.
  function toggleExpand(r: Route) {
    expandedId = expandedId === r.id ? null : r.id;
    applyMapPreview();
  }

  function toggleShowAll() {
    showAll = !showAll;
    applyMapPreview();
  }

  function openTrackForm() {
    const now = new Date();
    t1Str = toLocalInput(now);
    t0Str = toLocalInput(new Date(now.getTime() - 24 * 3600 * 1000));
    trackName = "";
    trackColor = nextColor(routes);
    windowPoints = null;
    fetchError = null;
    trackFormOpen = true;
  }

  // Changing the window invalidates any previously fetched track — the user
  // must re-fetch (or fall back to the in-memory filter) for the new span.
  $effect(() => {
    const _win = t0Str + "|" + t1Str;
    void _win;
    windowPoints = null;
    fetchError = null;
  });

  async function loadWindow() {
    if (!fetchTrackWindow) return;
    const t0 = fromLocalInput(t0Str);
    const t1 = fromLocalInput(t1Str);
    if (!t0 || !t1 || t1 <= t0) return;
    fetching = true;
    fetchError = null;
    try {
      windowPoints = await fetchTrackWindow(t0, t1);
    } catch (e) {
      fetchError = e instanceof Error ? e.message : String(e);
      windowPoints = null;
    } finally {
      fetching = false;
    }
  }

  // Points feeding the preview: the fetched window if loaded (authoritative for
  // the chosen span, including history older than positionHistory), else the
  // in-memory history filtered to the window.
  const effectivePoints = $derived.by(() => {
    const t0 = fromLocalInput(t0Str);
    const t1 = fromLocalInput(t1Str);
    if (!t0 || !t1 || t1 <= t0) return [] as PositionPoint[];
    if (windowPoints) return windowPoints;
    const lo = t0.getTime();
    const hi = t1.getTime();
    return positionHistory.filter((p) => {
      const t = p.ts instanceof Date ? p.ts.getTime() : new Date(p.ts).getTime();
      return t >= lo && t <= hi;
    });
  });

  // Live preview of the simplified track for the chosen window + granularity.
  const trackPreview = $derived.by(() => {
    if (!trackFormOpen) {
      return { waypoints: [] as LatLng[], capped: false, inWindow: 0, distanceNm: 0 };
    }
    const pts = effectivePoints.map((p) => ({ lat: p.lat, lng: p.lng }));
    const simp = simplifyTrack(pts, {
      granularityMeters: granularity,
      maxPoints: 500,
    });
    return {
      waypoints: simp.waypoints,
      capped: simp.capped,
      inWindow: pts.length,
      distanceNm: pathLengthMeters(simp.waypoints) / NM,
    };
  });

  // Push the preview polyline to the map while the form is open. On close,
  // restore whatever the route list wants shown (expanded route / show-all).
  $effect(() => {
    if (trackFormOpen && onPreviewRoutes) {
      onPreviewRoutes(
        trackPreview.waypoints.length
          ? [{ waypoints: trackPreview.waypoints, color: trackColor }]
          : []
      );
      return () => applyMapPreview();
    }
  });

  async function commitSaveTrack() {
    const name = trackName.trim();
    if (!name || trackPreview.waypoints.length < 2) return;
    await withStore((api) =>
      createRoute(api, {
        name,
        source: "track",
        color: trackColor,
        waypoints: trackPreview.waypoints,
      })
    );
    trackFormOpen = false;
  }

  // Resolve one end of the auto-route request from the chosen mode. Returns
  // null when the mode has no position behind it (no fix, no waypoints, or an
  // unparseable manual entry), which is what disables the Plan button.
  function endpoint(mode: EndpointMode, latStr: string, lngStr: string): LatLng | null {
    switch (mode) {
      case "boat":
        return boatPosition ?? null;
      case "first":
        return currentWaypoints.length
          ? { lat: currentWaypoints[0].lat, lng: currentWaypoints[0].lng }
          : null;
      case "last": {
        const w = currentWaypoints[currentWaypoints.length - 1];
        return w ? { lat: w.lat, lng: w.lng } : null;
      }
      case "manual": {
        const lat = parseFloat(latStr);
        const lng = parseFloat(lngStr);
        if (!isFinite(lat) || !isFinite(lng)) return null;
        if (lat < -90 || lat > 90 || lng < -180 || lng > 180) return null;
        return { lat, lng };
      }
    }
  }

  const autoStart = $derived(endpoint(autoFrom, autoFromLat, autoFromLng));
  const autoEnd = $derived(endpoint(autoTo, autoToLat, autoToLng));

  // Arm a map click to fill one end of the route. The picked point lands in
  // the manual lat/lon boxes and switches that end to "Lat / lon", so what the
  // form shows is exactly what will be sent — and stays editable by hand.
  function pickOnMap(which: "from" | "to") {
    if (!onRequestPick) return;
    if (pickingFor === which) {
      pickingFor = null;
      onCancelPick?.();
      return;
    }
    pickingFor = which;
    onRequestPick((p) => {
      const lat = p.lat.toFixed(6);
      const lng = p.lng.toFixed(6);
      if (which === "from") {
        autoFrom = "manual";
        autoFromLat = lat;
        autoFromLng = lng;
      } else {
        autoTo = "manual";
        autoToLat = lat;
        autoToLng = lng;
      }
      pickingFor = null;
    });
  }

  // The map's Routes toggle destroys this panel outright. If a pick was armed
  // when that happened, disarm it — otherwise the map is left in crosshair
  // mode with a handler pointing at state that no longer exists.
  onDestroy(() => {
    if (pickingFor !== null) onCancelPick?.();
  });

  function openAutoForm() {
    autoFrom = boatPosition ? "boat" : currentWaypoints.length ? "first" : "manual";
    autoTo = currentWaypoints.length ? "last" : "manual";
    autoResult = null;
    autoError = null;
    autoWasOptimize = false;
    autoName = "";
    autoColor = nextColor(routes);
    autoFormOpen = true;
  }

  function closeAutoForm() {
    autoFormOpen = false;
    autoResult = null;
    autoError = null;
    // Don't leave the map armed for a pick that has nowhere to land.
    if (pickingFor !== null) {
      pickingFor = null;
      onCancelPick?.();
    }
  }

  // Re-plan the active waypoints around land, shoals and obstructions.
  async function doOptimizeCurrent() {
    if (currentWaypoints.length < 2) return;
    autoFormOpen = true;
    autoPlanning = true;
    autoError = null;
    autoResult = null;
    autoWasOptimize = true;
    if (!autoName) autoColor = nextColor(routes);
    try {
      autoResult = await optimizeRoute({
        waypoints: currentWaypoints.map((w) => ({ lat: w.lat, lng: w.lng })),
        safeDepthFt: autoSafeFt.trim() ? parseFloat(autoSafeFt) : undefined,
        idealDepthFt: autoIdealFt.trim() ? parseFloat(autoIdealFt) : undefined,
        avoid: autoAvoidRestricted ? ["restricted"] : undefined,
        followChannelMarkers: autoFollowMarkers,
        keepWaypoints: autoKeepWaypoints,
      });
    } catch (e) {
      autoError = e instanceof Error ? e.message : String(e);
    } finally {
      autoPlanning = false;
    }
  }

  async function doPlanAuto() {
    const start = autoStart;
    const end = autoEnd;
    if (!start || !end) return;
    autoPlanning = true;
    autoError = null;
    autoResult = null;
    autoWasOptimize = false;
    try {
      autoResult = await planAutoRoute({
        start,
        end,
        safeDepthFt: autoSafeFt.trim() ? parseFloat(autoSafeFt) : undefined,
        idealDepthFt: autoIdealFt.trim() ? parseFloat(autoIdealFt) : undefined,
        avoid: autoAvoidRestricted ? ["restricted"] : undefined,
        followChannelMarkers: autoFollowMarkers,
      });
    } catch (e) {
      autoError = e instanceof Error ? e.message : String(e);
    } finally {
      autoPlanning = false;
    }
  }

  // Draw the planned route on the map while the form is open, and put the
  // route-list overlay back when it closes.
  $effect(() => {
    if (autoFormOpen && onPreviewRoutes) {
      onPreviewRoutes(
        autoResult?.waypoints.length ? [{ waypoints: autoResult.waypoints, color: autoColor }] : []
      );
      return () => applyMapPreview();
    }
  });

  async function loadAutoIntoNav() {
    if (!autoResult) return;
    if (
      currentWaypoints.length > 0 &&
      !confirm(`Replace the current ${currentWaypoints.length} waypoint(s) with the planned route?`)
    ) {
      return;
    }
    busy = true;
    error = null;
    try {
      await onLoadRoute(autoResult.waypoints);
      closeAutoForm();
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      busy = false;
    }
  }

  async function saveAutoAsRoute() {
    const name = autoName.trim();
    if (!name || !autoResult || autoResult.waypoints.length < 2) return;
    await withStore((api) =>
      createRoute(api, {
        name,
        source: "auto",
        color: autoColor,
        waypoints: autoResult!.waypoints,
      })
    );
    autoName = "";
  }

  function fmtDate(iso: string): string {
    const d = new Date(iso);
    return isNaN(d.getTime()) ? "" : d.toLocaleDateString();
  }

  // GPX export is client-side only (build the file, trigger a download) — for
  // carrying a route to another plotter, e.g. Garmin/GPX/*.gpx on an SD card.
  function exportCurrentGpx() {
    const today = new Date().toISOString().slice(0, 10);
    downloadGpx(
      `Waypoints ${today}`,
      currentWaypoints.map((w) => ({ lat: w.lat, lng: w.lng }))
    );
  }

  const importKindLabel = { route: "route", track: "track", waypoints: "loose waypoints" };

  async function openImport(files: FileList | null) {
    if (!files || files.length === 0) return;
    error = null;
    const drafts: ImportDraft[] = [];
    const problems: string[] = [];
    for (const file of Array.from(files)) {
      try {
        const items = parseGpx(await file.text(), file.name);
        for (const item of items) {
          // Loose waypoints are usually marks, not a course, so they're only
          // pre-selected when the file has nothing better.
          const selected = item.kind !== "waypoints" || items.length === 1;
          const color = nextColor([...routes, ...drafts] as Route[]);
          drafts.push({ ...item, selected, color });
        }
      } catch (e) {
        problems.push(`${file.name}: ${e instanceof Error ? e.message : String(e)}`);
      }
    }
    importDrafts = drafts;
    if (problems.length) error = problems.join(" ");
  }

  // Draw the selected imports on the map while they're under review.
  $effect(() => {
    if (importDrafts.length > 0 && onPreviewRoutes) {
      onPreviewRoutes(
        importDrafts
          .filter((d) => d.selected)
          .map((d) => ({ waypoints: d.waypoints, color: d.color }))
      );
      return () => applyMapPreview();
    }
  });

  async function commitImport() {
    const drafts = importReady;
    const knownIds = new Set(routes.map((r) => r.id));
    const saved = new Set<ImportDraft>();
    let failure: string | null = null;
    await withStore(async (api) => {
      for (const d of drafts) {
        try {
          await createRoute(api, {
            name: d.name.trim(),
            source: d.kind === "track" ? "track" : "manual",
            color: d.color,
            waypoints: d.waypoints.map(({ lat, lng }) => ({ lat, lng })),
          });
          saved.add(d);
        } catch (e) {
          failure = `Couldn't save "${d.name.trim()}": ${e instanceof Error ? e.message : String(e)}`;
          return;
        }
      }
    });
    if (failure) {
      // Keep what didn't save so it can be retried without duplicating the rest.
      error = failure;
      importDrafts = importDrafts.filter((d) => !saved.has(d));
      return;
    }
    if (saved.size < drafts.length) return;
    importDrafts = [];
    // The preview effect's teardown redraws from the state before this change,
    // so let it run before drawing the new route.
    await tick();
    // Leave a single import open and drawn, ready to load.
    const added = routes.filter((r) => !knownIds.has(r.id));
    if (drafts.length === 1 && added.length === 1) {
      expandedId = added[0].id;
      applyMapPreview();
    }
  }
</script>

<div class="flex flex-col gap-2 p-2 text-sm text-white">
  <div class="flex items-center justify-between">
    <div class="font-bold">Routes</div>
    <button
      class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
      onclick={refresh}
      disabled={loading || busy}
      title="Reload routes from the cloud"
    >
      {loading ? "…" : loaded ? "Refresh" : "Load"}
    </button>
  </div>

  {#if error}
    <div class="text-warning-dark text-xs border border-warning-medium rounded px-2 py-1">
      {error}
    </div>
  {/if}

  {#if !routesAvailable()}
    <div class="text-xs opacity-70">Connecting to the navigation service…</div>
  {:else}
    {#if loaded && routes.length === 0}
      <div class="text-xs opacity-60">No saved routes yet.</div>
    {/if}

    {#if routes.length > 0}
      <label class="flex items-center gap-1.5 text-xs opacity-80 cursor-pointer select-none">
        <input type="checkbox" checked={showAll} onchange={toggleShowAll} />
        Show all on map
      </label>
    {/if}

    <div class="flex flex-col">
      {#each sortedRoutes as r (r.id)}
        <div class="border-b border-dark/60 last:border-b-0">
          <!-- Dense row: swatch + name + distance. Click toggles the menu below. -->
          <div class="flex items-center gap-2 py-0.5">
            <span
              class="inline-block w-3 h-3 rounded-sm shrink-0"
              style="background:{r.color ?? '#888'}"
            ></span>
            {#if renamingId === r.id}
              <!-- svelte-ignore a11y_autofocus -->
              <input
                class="flex-1 bg-dark px-1 rounded text-white"
                bind:value={renameValue}
                autofocus
                onkeydown={(e) => e.key === "Enter" && commitRename(r)}
                onblur={() => commitRename(r)}
              />
            {:else}
              <button
                class="flex-1 min-w-0 text-left truncate hover:text-accent"
                title="Show on map / options"
                onclick={() => toggleExpand(r)}
              >
                <span class:font-bold={expandedId === r.id}>{r.name}</span>
                {#if r.scope === "parent"}
                  <span
                    class="text-[10px] uppercase opacity-40"
                    title="Inherited from a parent location — read-only here"
                  >
                    · inherited</span
                  >
                {/if}
              </button>
            {/if}
            <span class="text-xs opacity-50 shrink-0 tabular-nums"
              >{r.stats?.distanceNm.toFixed(1)} nm</span
            >
          </div>

          {#if expandedId === r.id}
            <div class="flex flex-col gap-1 pb-1.5 pl-5">
              <div class="flex items-center gap-2 text-xs opacity-60">
                <span>{r.stats?.count} pts</span>
                <span>·</span>
                <span class="uppercase">{r.source}</span>
                {#if r.createdAt}<span>·</span><span>{fmtDate(r.createdAt)}</span>{/if}
                {#if r.scope !== "parent"}
                  <span>·</span>
                  <label class="flex items-center gap-1 cursor-pointer" title="Route color">
                    Color
                    <input
                      type="color"
                      class="w-6 h-5 bg-transparent border border-dark rounded cursor-pointer p-0 align-middle"
                      value={r.color ?? "#ff8800"}
                      disabled={busy}
                      onchange={(e) => setColor(r, (e.currentTarget as HTMLInputElement).value)}
                    />
                  </label>
                {/if}
              </div>
              <div class="flex flex-wrap gap-1 text-xs">
                <button
                  class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
                  onclick={() => doLoad(r)}
                  disabled={busy}>Load</button
                >
                <button
                  class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
                  onclick={() => doLoad(r, true)}
                  disabled={busy}
                  title="Load this route in reverse (navigate the other way)">Reverse</button
                >
                <button
                  class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark"
                  onclick={() => downloadGpx(r.name, r.waypoints)}
                  title="Download this route as a GPX file (e.g. for a Garmin memory card)"
                  >GPX</button
                >
                <!-- Inherited (parent-location) routes are read-only here. -->
                {#if r.scope !== "parent"}
                  <button
                    class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
                    onclick={() => doReplaceWithCurrent(r)}
                    disabled={busy || currentWaypoints.length < 2}
                    title="Overwrite this route with the current active waypoints"
                    >Replace w/ current</button
                  >
                  <button
                    class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark"
                    onclick={() => startRename(r)}>Rename</button
                  >
                  <button
                    class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark text-warning-dark"
                    onclick={() => doDelete(r)}
                    disabled={busy}>Delete</button
                  >
                {/if}
              </div>
            </div>
          {/if}
        </div>
      {/each}
    </div>

    {#if sizeWarning(routes)}
      <div class="text-warning-dark text-[11px]">
        Saved routes are getting large — consider deleting unused ones.
      </div>
    {/if}

    <!-- Auto route: ask the chart server to plan a course over the ENC depth
         data between two points, review it, then load or save it. -->
    {#if autoFormOpen}
      <div class="flex flex-col gap-1 border border-dark rounded px-2 py-1">
        <div class="text-xs opacity-70">Auto route</div>

        <div class="text-xs flex items-center gap-2">
          <span>From</span>
          <select class="bg-dark px-1 rounded text-white flex-1" bind:value={autoFrom}>
            <option value="boat" disabled={!boatPosition}>Boat</option>
            <option value="first" disabled={currentWaypoints.length === 0}>First waypoint</option>
            <option value="manual">Lat / lon</option>
          </select>
          {#if onRequestPick}
            <button
              class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark shrink-0"
              class:bg-dark={pickingFor === "from"}
              onclick={() => pickOnMap("from")}
              title="Click a spot on the map to start from"
            >
              {pickingFor === "from" ? "Cancel" : "Map"}
            </button>
          {/if}
        </div>
        {#if autoFrom === "manual"}
          <div class="flex gap-1 text-xs pl-10">
            <input
              class="bg-dark px-1 rounded text-white w-24"
              placeholder="lat"
              bind:value={autoFromLat}
            />
            <input
              class="bg-dark px-1 rounded text-white w-24"
              placeholder="lon"
              bind:value={autoFromLng}
            />
          </div>
        {/if}

        <div class="text-xs flex items-center gap-2">
          <span>To</span>
          <select class="bg-dark px-1 rounded text-white flex-1" bind:value={autoTo}>
            <option value="last" disabled={currentWaypoints.length === 0}>Last waypoint</option>
            <option value="manual">Lat / lon</option>
          </select>
          {#if onRequestPick}
            <button
              class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark shrink-0"
              class:bg-dark={pickingFor === "to"}
              onclick={() => pickOnMap("to")}
              title="Click a spot on the map to set the destination"
            >
              {pickingFor === "to" ? "Cancel" : "Map"}
            </button>
          {/if}
        </div>
        {#if autoTo === "manual"}
          <div class="flex gap-1 text-xs pl-10">
            <input
              class="bg-dark px-1 rounded text-white w-24"
              placeholder="lat"
              bind:value={autoToLat}
            />
            <input
              class="bg-dark px-1 rounded text-white w-24"
              placeholder="lon"
              bind:value={autoToLng}
            />
          </div>
        {/if}

        <div class="flex gap-2 text-xs">
          <label
            class="flex items-center gap-1"
            title="Hard limit — the route never crosses water charted shoaler than this. Blank uses the boat's configured draft."
          >
            Safe
            <input
              type="number"
              min="1"
              step="1"
              class="bg-dark px-1 rounded text-white w-14"
              placeholder="draft"
              bind:value={autoSafeFt}
            />
            ft
          </label>
          <label
            class="flex items-center gap-1"
            title="Preference — among safe routes, prefer the one that stays this deep. Blank uses the boat's configured ideal depth."
          >
            Ideal
            <input
              type="number"
              min="1"
              step="1"
              class="bg-dark px-1 rounded text-white w-14"
              placeholder="2x draft"
              bind:value={autoIdealFt}
            />
            ft
          </label>
        </div>
        <label class="flex items-center gap-1.5 text-xs opacity-80 cursor-pointer select-none">
          <input type="checkbox" bind:checked={autoAvoidRestricted} />
          Steer around restricted areas
        </label>
        <label
          class="flex items-center gap-1.5 text-xs opacity-80 cursor-pointer select-none"
          title="Prefer the water between the charted lateral and safe-water marks over merely the deepest safe water. A preference, not a rule — and it changes nothing where nothing is marked."
        >
          <input type="checkbox" bind:checked={autoFollowMarkers} />
          Follow the channel markers
        </label>
        <label
          class="flex items-center gap-1.5 text-xs opacity-80 cursor-pointer select-none"
          title="Off, the route may be straightened through waypoints it doesn't need"
        >
          <input type="checkbox" bind:checked={autoKeepWaypoints} />
          Optimize: keep every waypoint
        </label>

        {#if pickingFor && pickArmed}
          <div class="text-xs text-accent">
            Click the map to set the {pickingFor === "to" ? "destination" : "start"}.
          </div>
        {/if}

        <div class="flex gap-2 text-xs">
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
            onclick={doPlanAuto}
            disabled={autoPlanning || !autoStart || !autoEnd}
            title={!autoStart || !autoEnd ? "Pick a start and a destination" : ""}
          >
            {autoPlanning ? "Planning…" : "Plan"}
          </button>
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
            onclick={doOptimizeCurrent}
            disabled={autoPlanning || currentWaypoints.length < 2}
            title={currentWaypoints.length < 2
              ? "Needs at least 2 active waypoints"
              : "Re-plan the active waypoints around land, shoals and obstructions"}
          >
            Optimize current
          </button>
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark"
            onclick={closeAutoForm}>Close</button
          >
        </div>

        {#if autoError}
          <div class="text-warning-dark text-xs border border-warning-medium rounded px-2 py-1">
            {autoError}
          </div>
        {/if}

        {#if autoResult}
          <div class="text-xs opacity-70">
            {autoResult.waypoints.length} waypoints · {metresToNm(
              autoResult.distance_meters
            ).toFixed(1)} nm
            <!-- direct_meters is the straight line when planning, and the
                 route as it stood when optimising — so the comparison is
                 against the right thing either way. -->
            <span class="opacity-60">
              ({autoWasOptimize ? "was" : "direct"}
              {metresToNm(autoResult.direct_meters).toFixed(1)} nm)
            </span>
          </div>
          <!-- Everything the chart could not promise. Worth reading before
               steering it: the planner only knows what the ENC charts. -->
          <ul class="text-[11px] text-warning-dark list-disc pl-4">
            {#each routeCautions(autoResult) as caution}
              <li>{caution}</li>
            {/each}
          </ul>
          <div class="text-[11px] opacity-50">
            Planned against charted depths only — check it against your own eyes and sounder.
          </div>
          <div class="flex flex-wrap items-center gap-1 text-xs">
            <button
              class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
              onclick={loadAutoIntoNav}
              disabled={busy || autoResult.waypoints.length < 2}
              title="Replace the active waypoints with this route">Load into nav</button
            >
            <label class="flex items-center gap-1 cursor-pointer" title="Route color">
              <input
                type="color"
                class="w-6 h-5 bg-transparent border border-dark rounded cursor-pointer p-0"
                bind:value={autoColor}
              />
            </label>
            <input
              class="bg-dark px-1 rounded text-white flex-1 min-w-24"
              placeholder="Save as…"
              bind:value={autoName}
              onkeydown={(e) => e.key === "Enter" && saveAutoAsRoute()}
            />
            <button
              class="px-1.5 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
              onclick={saveAutoAsRoute}
              disabled={busy || !autoName.trim()}>Save</button
            >
          </div>
        {/if}
      </div>
    {:else}
      <div class="flex gap-1">
        <button
          class="flex-1 px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40 text-xs"
          onclick={openAutoForm}
          disabled={busy}
          title="Plan a course over the charted depths between two points"
        >
          Auto route…
        </button>
        <button
          class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40 text-xs"
          onclick={doOptimizeCurrent}
          disabled={busy || currentWaypoints.length < 2}
          title={currentWaypoints.length < 2
            ? "Needs at least 2 active waypoints"
            : `Re-plan the current ${currentWaypoints.length} waypoints around land, shoals and obstructions`}
        >
          Optimize current
        </button>
      </div>
    {/if}

    <!-- Save current active waypoints as a route. -->
    {#if saveCurrentOpen}
      <div class="flex flex-col gap-1 border border-dark rounded px-2 py-1">
        <div class="text-xs opacity-70">Save {currentWaypoints.length} active waypoint(s)</div>
        <input
          class="bg-dark px-1 rounded text-white"
          placeholder="Route name"
          bind:value={saveCurrentName}
        />
        <label class="text-xs flex items-center gap-1.5">
          Color
          <input
            type="color"
            class="w-6 h-5 bg-transparent border border-dark rounded cursor-pointer p-0"
            bind:value={saveCurrentColor}
          />
        </label>
        <div class="flex gap-2 text-xs">
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
            onclick={commitSaveCurrent}
            disabled={busy || !saveCurrentName.trim()}>Save</button
          >
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark"
            onclick={() => (saveCurrentOpen = false)}>Cancel</button
          >
        </div>
      </div>
    {:else}
      <button
        class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40 text-xs"
        onclick={openSaveCurrent}
        disabled={busy || currentWaypoints.length === 0}
        title={currentWaypoints.length === 0 ? "No active waypoints" : ""}
      >
        Save current waypoints…
      </button>
    {/if}

    <button
      class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40 text-xs"
      onclick={exportCurrentGpx}
      disabled={currentWaypoints.length === 0}
      title={currentWaypoints.length === 0
        ? "No active waypoints"
        : "Download the current waypoints as a GPX route file (e.g. for a Garmin memory card)"}
    >
      Download current as GPX
    </button>

    <!-- Import routes/tracks from a GPX file, after a look at what's in it. -->
    <input
      type="file"
      accept=".gpx,application/gpx+xml"
      multiple
      class="hidden"
      aria-label="GPX file"
      bind:this={importInput}
      onchange={async (e) => {
        const input = e.currentTarget;
        await openImport(input.files);
        input.value = ""; // so picking the same file again still fires
      }}
    />
    {#if importDrafts.length > 0}
      <div class="flex flex-col gap-1 border border-dark rounded px-2 py-1">
        <div class="text-xs opacity-70">Import from GPX</div>
        {#each importDrafts as d}
          <div class="flex items-center gap-1.5 text-xs">
            <input type="checkbox" aria-label="Import {d.name}" bind:checked={d.selected} />
            <input
              type="color"
              title="Route color"
              class="w-6 h-5 bg-transparent border border-dark rounded cursor-pointer p-0 shrink-0"
              bind:value={d.color}
            />
            <input
              class="bg-dark px-1 rounded text-white flex-1 min-w-0"
              placeholder="Route name"
              bind:value={d.name}
            />
          </div>
          <div class="text-[11px] opacity-60 pl-5">
            {importKindLabel[d.kind]} · {d.sourceCount === d.waypoints.length
              ? `${d.waypoints.length} pts`
              : `${d.sourceCount} points → ${d.waypoints.length} waypoints`} · {(
              pathLengthMeters(d.waypoints) / NM
            ).toFixed(1)} nm
          </div>
        {/each}
        <div class="flex gap-2 text-xs">
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
            onclick={commitImport}
            disabled={busy || importReady.length === 0}
            >{importReady.length > 1 ? `Save ${importReady.length} routes` : "Save"}</button
          >
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark"
            onclick={() => (importDrafts = [])}
            disabled={busy}>Cancel</button
          >
        </div>
      </div>
    {:else}
      <button
        class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40 text-xs"
        onclick={() => importInput?.click()}
        disabled={busy}
        title="Add routes or tracks from a GPX file to the saved routes"
      >
        Import GPX…
      </button>
    {/if}

    <!-- Capture recorded track as a route. -->
    {#if trackFormOpen}
      <div class="flex flex-col gap-1 border border-dark rounded px-2 py-1">
        <div class="text-xs opacity-70">Save track as route</div>
        <label class="text-xs flex flex-col gap-0.5">
          From
          <input type="datetime-local" class="bg-dark px-1 rounded text-white" bind:value={t0Str} />
        </label>
        <label class="text-xs flex flex-col gap-0.5">
          To
          <input type="datetime-local" class="bg-dark px-1 rounded text-white" bind:value={t1Str} />
        </label>
        <label class="text-xs flex items-center gap-2">
          Granularity
          <input
            type="number"
            min="10"
            step="10"
            class="bg-dark px-1 rounded text-white w-20"
            bind:value={granularity}
          />
          m
        </label>
        {#if fetchTrackWindow}
          <div class="flex items-center gap-2 text-xs">
            <button
              class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
              onclick={loadWindow}
              disabled={fetching}
              title="Pull the full recorded track for this window from the cloud"
            >
              {fetching ? "Loading…" : "Load full history"}
            </button>
            <span class="opacity-60">
              {windowPoints ? `fetched ${windowPoints.length} pts` : "using loaded track"}
            </span>
          </div>
          {#if fetchError}
            <div class="text-warning-dark text-xs">{fetchError}</div>
          {/if}
        {/if}
        <div class="text-xs opacity-70">
          {trackPreview.inWindow} track points → {trackPreview.waypoints.length} waypoints ({trackPreview.distanceNm.toFixed(
            1
          )} nm)
          {#if trackPreview.capped}<span class="text-warning-dark"> · capped at 500</span>{/if}
        </div>
        <input
          class="bg-dark px-1 rounded text-white"
          placeholder="Route name"
          bind:value={trackName}
        />
        <label class="text-xs flex items-center gap-1.5">
          Color
          <input
            type="color"
            class="w-6 h-5 bg-transparent border border-dark rounded cursor-pointer p-0"
            bind:value={trackColor}
          />
        </label>
        <div class="flex gap-2 text-xs">
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40"
            onclick={commitSaveTrack}
            disabled={busy || !trackName.trim() || trackPreview.waypoints.length < 2}>Save</button
          >
          <button
            class="px-2 py-0.5 border border-dark rounded hover:bg-dark"
            onclick={() => (trackFormOpen = false)}>Cancel</button
          >
        </div>
      </div>
    {:else}
      <button
        class="px-2 py-0.5 border border-dark rounded hover:bg-dark disabled:opacity-40 text-xs"
        onclick={openTrackForm}
        disabled={busy}
      >
        Save track as route…
      </button>
    {/if}
  {/if}
</div>
