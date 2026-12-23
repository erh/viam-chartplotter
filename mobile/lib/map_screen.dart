import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/foundation.dart'
    show defaultTargetPlatform, kIsWeb, TargetPlatform;
import 'package:flutter/material.dart';
import 'package:flutter/services.dart' show SystemUiOverlayStyle;
import 'package:flutter_map/flutter_map.dart';
import 'package:latlong2/latlong.dart';
import 'package:wakelock_plus/wakelock_plus.dart';

import 'about_screen.dart';
import 'ais.dart';
import 'anchor/anchor_alarm.dart';
import 'anchor/anchor_chip.dart';
import 'anchor/anchor_sheet.dart';
import 'app_config.dart';
import 'map/ais_markers.dart';
import 'map/heading_line.dart';
import 'map/measure.dart';
import 'map/nautical_scalebar.dart';

import 'boat_state.dart';
import 'camera_screen.dart';
import 'data_drawer.dart';
import 'debug_screen.dart';
import 'forecast.dart';
import 'fuel_screen.dart';
import 'chart/chart_search.dart';
import 'chart/navaid_icon.dart';
import 'chart/navaids.dart';
import 'chart/structure_icon.dart';
import 'chart/structures.dart';
import 'chart/areas.dart';
import 'chart/bbox_source.dart';
import 'map/ais_sheet.dart';
import 'map/map_attribution.dart';
import 'map/map_controls.dart';
import 'map/map_layers.dart';
import 'map/search_sheet.dart';
import 'map/tile_cache.dart';
import 'map/wind_overlay.dart';
import 'routes/auto_route_sheet.dart';
import 'routes/route_store.dart' show NavWaypoint;
import 'routes/routes_sheet.dart';
import 'settings.dart';
import 'tile_sources.dart';
import 'track.dart';
import 'viam_connection.dart';
import 'weather.dart';

/// Full-screen chart with a heading-rotated boat marker. The data readouts live
/// in a dashboard drawer (DataDrawer) rather than overlaid on the chart; only
/// map *controls* (layer switcher, dashboard button, recenter) sit on top.
///
/// This file owns the screen's *composition and state*. The pieces live beside
/// it so parallel work doesn't collide in one file:
///   map/map_layers.dart    — the FlutterMap child stack (chart, AIS, boat)
///   map/map_controls.dart  — the floating buttons, layer switcher, chips
///   map/wind_overlay.dart  — the wind field, its markers and forecast slider
///   map/ais_sheet.dart     — the AIS target detail sheet
///   map/boat_marker.dart   — the own-boat marker
class MapScreen extends StatefulWidget {
  const MapScreen({
    super.key,
    required this.state,
    required this.connection,
    this.onSwitchBoat,
    this.onSignIn,
  });
  final BoatState state;
  final ViamConnection connection;

  /// Disconnect and return to the machine picker. Null on the API-key /
  /// chart-only path, where there is no boat list to go back to.
  final VoidCallback? onSwitchBoat;

  /// Return to the login screen. Set only while browsing charts signed out,
  /// where there is no connection to retry either.
  final VoidCallback? onSignIn;

  @override
  State<MapScreen> createState() => _MapScreenState();
}

class _MapScreenState extends State<MapScreen> {
  final GlobalKey<ScaffoldState> _scaffoldKey = GlobalKey<ScaffoldState>();
  final MapController _map = MapController();
  final Settings _settings = Settings.instance;
  late TileSource _base = baseLayers.firstWhere(
      (b) => b.id == _settings.baseLayerId,
      orElse: () => baseLayers.first);
  bool _followedFirstFix = false;

  // A persisted view means the user deliberately left the map somewhere —
  // the first GPS fix must not stomp it (J6), and follow starts suspended.
  late final bool _restoredView =
      _settings.mapCenter != null && _settings.mapZoom != null;
  Timer? _persistViewDebounce;

  // Follow mode (J4): keep the boat anchored on screen on every position
  // update; a user drag suspends it, the FAB resumes.
  late bool _followBoat = !_restoredView;

  // Measure tool (J1): tap sets the anchor, a second tap the end, further
  // taps restart from a new anchor; toggling the tool off clears.
  bool _measureMode = false;
  LatLng? _measureA;
  LatLng? _measureB;

  void _toggleMeasure() {
    setState(() {
      _measureMode = !_measureMode;
      _measureA = null;
      _measureB = null;
    });
  }

  // Point weather sample callout (F7): where it was taken and what it read.
  ({LatLng point, List<String> lines})? _weatherSample;

  void _onMapTap(LatLng point) {
    // An open weather callout absorbs the tap: tap-away dismisses (F7).
    if (_weatherSample != null) {
      setState(() => _weatherSample = null);
      return;
    }
    // Armed auto-route: the tap is the destination.
    if (_autoRouteArmed) {
      setState(() => _autoRouteArmed = false);
      unawaited(_planAutoRouteTo(point));
      return;
    }
    // Armed anchor placement: the tap is where the anchor is.
    final anchorFt = _anchorPickFt;
    if (anchorFt != null) {
      setState(() => _anchorPickFt = null);
      unawaited(_setAnchorAt(point, anchorFt));
      return;
    }
    // Armed waypoint edits (E1) take the tap first: move, then insert. Both
    // commit exactly one RPC per gesture (tap-to-place, not drag-per-frame).
    final movingId = _movingWaypointId;
    if (movingId != null) {
      setState(() => _movingWaypointId = null);
      _navEdit(() => widget.connection.moveNavWaypoint(movingId, point));
      return;
    }
    final beforeId = _insertBeforeId;
    if (beforeId != null) {
      setState(() => _insertBeforeId = null);
      _navEdit(
          () => widget.connection.insertNavWaypointBefore(beforeId, point));
      return;
    }
    if (!_measureMode) return;
    setState(() {
      if (_measureA == null || _measureB != null) {
        _measureA = point; // first tap, or restart after a complete leg
        _measureB = null;
      } else {
        _measureB = point;
      }
    });
  }

  // ---- anchor alarm ----------------------------------------------------
  // The radius (feet) to drop the anchor with once the chart is tapped; null
  // when no tap is awaited.
  int? _anchorPickFt;

  Future<void> _openAnchorSheet() async {
    final pickFt = await showModalBottomSheet<int>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (_) => AnchorSheet(
          state: widget.state, send: widget.connection.anchorCommand),
    );
    if (pickFt == null || !mounted) return;
    setState(() {
      _anchorPickFt = pickFt;
      _autoRouteArmed = false;
      _movingWaypointId = null;
      _insertBeforeId = null;
    });
  }

  Future<void> _setAnchorAt(LatLng point, int radiusFt) async {
    try {
      await widget.connection.anchorCommand({
        'set_anchor': {
          'latitude': point.latitude,
          'longitude': point.longitude,
          'radius_m': feetToMetres(radiusFt),
        }
      });
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('Anchor not set: $e')));
    }
  }

  // ---- waypoint editing (E1) -------------------------------------------
  // Long-press adds; tapping a waypoint opens a sheet with move / insert /
  // delete / clear. Move and insert arm a tap-to-place mode (banner below):
  // one deliberate tap = one route edit (NavigateRoute), which is the
  // touch equivalent of the web's drag-commit-on-release.
  String? _movingWaypointId;
  String? _insertBeforeId;

  bool get _waypointModeArmed =>
      _movingWaypointId != null || _insertBeforeId != null;

  /// Run one waypoint edit, surfacing failure — the optimistic state was
  /// already rolled back by the connection's refetch.
  Future<void> _navEdit(Future<void> Function() fn) async {
    try {
      await fn();
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('Route update failed: $e')));
    }
  }

  /// Long-press arbitration (E1 vs F7), the interaction spec: while a
  /// weather field is displayed (wind or waves on, within the zoom gate),
  /// long-press SAMPLES WEATHER — you're looking at weather, and there is
  /// no other way to read a point value on touch. With weather off,
  /// long-press adds a waypoint. Never both.
  void _onMapLongPress(LatLng point) {
    if (_measureMode ||
        _waypointModeArmed ||
        _autoRouteArmed ||
        _anchorPickFt != null) {
      return; // don't fight other modes
    }
    final weatherShowing = (_wind.on || _wind.wavesOn) &&
        WindOverlayController.weatherVisibleAtZoom(() {
          try {
            return _map.camera.zoom;
          } catch (_) {
            return 0.0;
          }
        }());
    if (weatherShowing) {
      final s = widget.state;
      final sample = _wind.samplePoint(point.longitude, point.latitude);
      double? rangeNm, brg;
      final boat = s.position;
      if (boat != null && _validPos(boat)) {
        rangeNm = distanceNm(boat, point);
        brg = bearingDeg(boat, point);
      }
      final lines = weatherSampleLines(
        rangeNm: rangeNm,
        bearingDeg: brg,
        windKt: sample.windKt,
        windFromDeg: sample.windFromDeg,
        waveM: sample.waveM,
        waveFromDeg: sample.waveFromDeg,
      );
      setState(() => _weatherSample = (
            point: point,
            lines: lines.isEmpty ? const ['no weather data here'] : lines,
          ));
      return;
    }
    if (widget.connection.navApi == null) return;
    _navEdit(() => widget.connection.addNavWaypoint(point));
  }

  void _showWaypointSheet(int index, NavWaypoint w) {
    final total = widget.state.navWaypoints.length;
    showModalBottomSheet<void>(
      context: context,
      showDragHandle: true,
      builder: (ctx) => SafeArea(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            ListTile(
              title: Text('Waypoint ${index + 1} of $total'),
              subtitle: Text(
                  '${w.pos.latitude.toStringAsFixed(5)}, '
                  '${w.pos.longitude.toStringAsFixed(5)}'
                  '${w.isPending ? ' · syncing…' : ''}'),
            ),
            ListTile(
              leading: const Icon(Icons.open_with),
              title: const Text('Move — then tap the new spot'),
              enabled: !w.isPending,
              onTap: () {
                Navigator.pop(ctx);
                setState(() {
                  _movingWaypointId = w.id;
                  _insertBeforeId = null;
                });
              },
            ),
            ListTile(
              leading: const Icon(Icons.add_location_alt),
              title: const Text('Insert before — tap where'),
              enabled: !w.isPending,
              onTap: () {
                Navigator.pop(ctx);
                setState(() {
                  _insertBeforeId = w.id;
                  _movingWaypointId = null;
                });
              },
            ),
            ListTile(
              leading: const Icon(Icons.delete_outline),
              title: const Text('Delete waypoint'),
              onTap: () {
                Navigator.pop(ctx);
                _navEdit(() => widget.connection.removeNavWaypoint(w.id));
              },
            ),
            ListTile(
              leading: const Icon(Icons.clear_all, color: Colors.redAccent),
              title: const Text('Clear entire route…',
                  style: TextStyle(color: Colors.redAccent)),
              onTap: () async {
                Navigator.pop(ctx);
                // Deliberate two-step confirm (web arms clearConfirmArmed).
                final ok = await showDialog<bool>(
                  context: context,
                  builder: (dctx) => AlertDialog(
                    title: const Text('Clear route?'),
                    content: Text('Remove all $total waypoints?'),
                    actions: [
                      TextButton(
                          onPressed: () => Navigator.pop(dctx, false),
                          child: const Text('Cancel')),
                      FilledButton(
                        style: FilledButton.styleFrom(
                            backgroundColor: Colors.red),
                        onPressed: () => Navigator.pop(dctx, true),
                        child: const Text('Clear route'),
                      ),
                    ],
                  ),
                );
                if (ok == true) {
                  await _navEdit(widget.connection.clearNavWaypoints);
                }
              },
            ),
            const SizedBox(height: 8),
          ],
        ),
      ),
    );
  }

  /// Numbered, tappable waypoint markers; pending (unacknowledged) ones
  /// render translucent.
  List<Marker> _waypointMarkers() {
    final wps = widget.state.navWaypoints;
    return [
      for (var i = 0; i < wps.length; i++)
        Marker(
          point: wps[i].pos,
          width: 40,
          height: 40,
          child: GestureDetector(
            behavior: HitTestBehavior.opaque,
            onTap: () => _showWaypointSheet(i, wps[i]),
            child: Center(
              child: Container(
                width: 26,
                height: 26,
                alignment: Alignment.center,
                decoration: BoxDecoration(
                  shape: BoxShape.circle,
                  color: Colors.purpleAccent
                      .withValues(alpha: wps[i].isPending ? 0.45 : 0.95),
                  border: Border.all(color: Colors.white, width: 2),
                ),
                child: Text(
                  '${i + 1}',
                  style: const TextStyle(
                      color: Colors.white,
                      fontSize: 12,
                      fontWeight: FontWeight.bold),
                ),
              ),
            ),
          ),
        ),
    ];
  }

  // Chart orientation. north-up = rotation locked to 0; course-up = the chart
  // rotates so the boat's course-over-ground points to the top of the screen.
  late bool _courseUp = _settings.courseUp;
  double _rotationDeg = 0; // live map rotation, mirrored from the camera

  late final WindOverlayController _wind =
      WindOverlayController(state: widget.state);

  // Local forecast (G2): slow-timer + moved-materially refresh, cached so a
  // dropout shows stale-but-labelled data. Rendered by the data panel.
  final ForecastService _forecast = ForecastService();
  Timer? _forecastTimer;

  Future<void> _maybeFetchForecast() async {
    final pos = widget.state.displayPosition;
    if (pos == null || !_validPos(pos)) return;
    if (!shouldRefresh(
        last: _forecast.last, pos: pos, now: DateTime.now())) {
      return;
    }
    try {
      await _forecast.fetch(pos.latitude, pos.longitude);
    } catch (_) {
      // Keep the cached value; the panel labels it stale.
    }
    if (mounted) setState(() {});
  }

  // Cached track segments (C2): recomputed only when the track grew or the
  // depth-colour mode flipped, not on every rebuild.
  List<({List<LatLng> points, Color color})> _trackSegs = const [];
  int _trackSegsForLen = -1;
  bool _trackSegsForDepthMode = false;

  List<({List<LatLng> points, Color color})> _trackSegments() {
    final pts = widget.state.track.points;
    final depthMode = _settings.depthColorTrack;
    if (pts.length != _trackSegsForLen ||
        depthMode != _trackSegsForDepthMode) {
      _trackSegs = trackSegments(pts, colorByDepth: depthMode);
      _trackSegsForLen = pts.length;
      _trackSegsForDepthMode = depthMode;
    }
    return _trackSegs;
  }

  // Saved-route previews (E2): pushed up by the routes sheet, kept on the
  // chart after it closes (the sheet covers the map, so previews are only
  // visible once it's gone). The toggle state rides along so a reopened
  // sheet shows what's previewed.
  Map<String, RoutePreview> _routePreviews = const {};
  Set<String> _previewedRouteIds = const {};
  bool _previewShowAll = false;
  // Save-from-track candidate (E3): the simplified geometry being previewed
  // in the sheet's dialog — exactly what would be saved.
  List<LatLng>? _trackCandidate;

  void _openRoutesSheet() {
    final api = widget.connection.navApi;
    if (api == null) return;
    showModalBottomSheet<void>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (_) => RoutesSheet(
        state: widget.state,
        api: api,
        onLoad: widget.connection.loadRouteWaypoints,
        previewedIds: _previewedRouteIds,
        showAll: _previewShowAll,
        fetchTrack: (widget.connection.history?.hasTrackWindow ?? false)
            ? (t0, t1) async => [
                  for (final e
                      in await widget.connection.history!.fetchTrackWindow(t0, t1))
                    e.p
                ]
            : null,
        onTrackPreview: (points) {
          if (mounted) setState(() => _trackCandidate = points);
        },
        onPreviews: (previews, ids, showAll) {
          if (!mounted) return;
          setState(() {
            _routePreviews = previews;
            _previewedRouteIds = ids;
            _previewShowAll = showAll;
          });
        },
      ),
    );
  }

  // ---- chart search + auto route ---------------------------------------
  // Search finds anything named in the ENC store and frames it on the map
  // (web: marineMap.svelte chart search). Auto route asks the chart server
  // for a waypoint list that stays off land and shoals (web: RoutesPanel's
  // auto form); on touch the destination is a tap or a search hit, so there
  // is no form — arm, tap, review, load.
  bool _autoRouteArmed = false;
  List<LatLng>? _autoRouteCandidate; // planned waypoints being previewed

  Future<void> _openSearch() async {
    // Rank by distance from the middle of what you're looking at, so "north
    // channel" finds the one on screen rather than one in Alaska.
    LatLng? origin;
    try {
      origin = _map.camera.center;
    } catch (_) {
      origin = widget.state.displayPosition;
    }
    final boat = widget.state.displayPosition;
    final choice = await showModalBottomSheet<SearchChoice>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (_) => ChartSearchSheet(
        origin: origin,
        canRoute: widget.connection.navApi != null &&
            boat != null &&
            _validPos(boat),
      ),
    );
    if (choice == null || !mounted) return;
    if (choice.route) {
      await _planAutoRouteTo(choice.hit.pos);
    } else {
      _goToHit(choice.hit);
    }
  }

  /// Go to a hit: centre on a point feature, frame an area one. Either way
  /// suspend follow, or the boat anchor yanks the view straight back.
  void _goToHit(SearchHit hit) {
    setState(() => _followBoat = false);
    final framing = framingFor(hit);
    if (framing.fit) {
      _map.fitCamera(CameraFit.bounds(
        bounds: LatLngBounds(
          LatLng(hit.bbox[1], hit.bbox[0]),
          LatLng(hit.bbox[3], hit.bbox[2]),
        ),
        padding: const EdgeInsets.all(80),
        maxZoom: 15,
      ));
    } else {
      _map.move(hit.pos, framing.zoom);
    }
  }

  /// Plan boat → [dest] on the chart server, preview it behind the sheet,
  /// and load it into the nav service if the skipper accepts.
  Future<void> _planAutoRouteTo(LatLng dest) async {
    final start = widget.state.displayPosition;
    if (start == null || !_validPos(start)) {
      ScaffoldMessenger.of(context).showSnackBar(const SnackBar(
          content: Text('No boat position to route from')));
      return;
    }
    final waypoints = await showModalBottomSheet<List<LatLng>>(
      context: context,
      showDragHandle: true,
      builder: (_) => AutoRouteSheet(
        base: AppConfig.tileBase.value,
        start: start,
        end: dest,
        // The operator's safe depth (A2) is the hard constraint; unset, the
        // server falls back to the boat's configured draft.
        safeDepthFt: _settings.safeDepthFt?.toDouble(),
        onPreview: (pts) {
          if (mounted) setState(() => _autoRouteCandidate = pts);
        },
      ),
    );
    if (!mounted) return;
    setState(() => _autoRouteCandidate = null);
    if (waypoints == null) return;
    // Deliberate confirm before replacing a route in use (web confirms too).
    final current = widget.state.navWaypoints.length;
    if (current > 0) {
      final ok = await showDialog<bool>(
        context: context,
        builder: (dctx) => AlertDialog(
          title: const Text('Replace route?'),
          content: Text(
              'Replace the current $current waypoint(s) with the planned route?'),
          actions: [
            TextButton(
                onPressed: () => Navigator.pop(dctx, false),
                child: const Text('Cancel')),
            FilledButton(
                onPressed: () => Navigator.pop(dctx, true),
                child: const Text('Replace')),
          ],
        ),
      );
      if (ok != true || !mounted) return;
    }
    await _navEdit(() => widget.connection.loadRouteWaypoints(waypoints));
  }

  // Per-area visibility (B3), seeded from the season window on every load
  // and deliberately NOT persisted (web does the same): a stale preference
  // would leave a seasonal closure switched on long after its window.
  final Map<String, bool> _areaOn = {};

  bool _areaVisible(AreaInfo a) => _areaOn[a.name] ?? a.inSeason;

  List<AreaInfo> get _visibleAreas =>
      [for (final a in widget.state.areas) if (_areaVisible(a)) a];

  // Navaids vector layer (B1): viewport-loaded via B4, shown at z >= 12
  // (below that the tile bakes nothing to replace — the tier is off — and
  // symbols would be soup anyway).
  static const double navaidMinZoom = 12;
  late final BboxFeatureSource<NavaidFeature> _navaids =
      BboxFeatureSource<NavaidFeature>(
    fetch: (w, s, e, n) =>
        fetchNavaids(AppConfig.tileBase.value, w, s, e, n),
  )..addListener(_rebuildNavaidsAndRepaint);
  List<Marker> _navaidMarkers = const [];

  void _rebuildNavaidsAndRepaint() {
    _rebuildNavaidMarkers();
    if (mounted) setState(() {});
  }

  void _rebuildNavaidMarkers() {
    final MapCamera camera;
    try {
      camera = _map.camera;
    } catch (_) {
      return;
    }
    if (camera.zoom < navaidMinZoom) {
      _navaidMarkers = const [];
      return;
    }
    final b = camera.visibleBounds;
    final latM = (b.north - b.south) * 0.2;
    final lonM = (b.east - b.west) * 0.2;
    _navaidMarkers = [
      for (final f in _navaids.features)
        if (f.pos.latitude >= b.south - latM &&
            f.pos.latitude <= b.north + latM &&
            f.pos.longitude >= b.west - lonM &&
            f.pos.longitude <= b.east + lonM)
          Marker(
            point: f.pos,
            // 44 pt tap target around the 24 px symbol; the footprint pixel
            // (12,18 of 24) sits at ~64% down the box — alignment keeps the
            // chart fix under the structure, letting the flare float above.
            width: 44,
            height: 44,
            alignment: const Alignment(0, 0.27),
            child: GestureDetector(
              behavior: HitTestBehavior.opaque,
              onTap: () => _showNavaidSheet(f),
              child: Center(child: NavaidIcon(feature: f)),
            ),
          ),
    ];
  }

  void _showNavaidSheet(NavaidFeature f) {
    final lines = navaidSheetLines(f.props);
    showModalBottomSheet<void>(
      context: context,
      showDragHandle: true,
      builder: (ctx) => SafeArea(
        child: Padding(
          padding: const EdgeInsets.fromLTRB(20, 0, 20, 20),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(children: [
                NavaidIcon(feature: f),
                const SizedBox(width: 10),
                Expanded(
                  child: Text(lines.first,
                      style: Theme.of(ctx).textTheme.titleLarge),
                ),
              ]),
              const SizedBox(height: 4),
              for (final l in lines.skip(1))
                Padding(
                  padding: const EdgeInsets.symmetric(vertical: 3),
                  child: Text(l, style: const TextStyle(fontSize: 15)),
                ),
            ],
          ),
        ),
      ),
    );
  }

  // Structures vector layer (B2): bridges / overhead cables / pipes /
  // conveyors, viewport-loaded, shown at z >= 14 where the tile skips them.
  static const double structureMinZoom = 14;
  late final BboxFeatureSource<StructureFeature> _structures =
      BboxFeatureSource<StructureFeature>(
    fetch: (w, s, e, n) =>
        fetchStructures(AppConfig.tileBase.value, w, s, e, n),
  )..addListener(_rebuildStructuresAndRepaint);
  List<Marker> _structureMarkers = const [];
  List<StructureFeature> _structuresInView = const [];

  void _rebuildStructuresAndRepaint() {
    _rebuildStructureMarkers();
    if (mounted) setState(() {});
  }

  void _rebuildStructureMarkers() {
    final MapCamera camera;
    try {
      camera = _map.camera;
    } catch (_) {
      return;
    }
    if (camera.zoom < structureMinZoom) {
      _structureMarkers = const [];
      _structuresInView = const [];
      return;
    }
    final b = camera.visibleBounds;
    final latM = (b.north - b.south) * 0.2;
    final lonM = (b.east - b.west) * 0.2;
    _structuresInView = [
      for (final f in _structures.features)
        if (f.anchor.latitude >= b.south - latM &&
            f.anchor.latitude <= b.north + latM &&
            f.anchor.longitude >= b.west - lonM &&
            f.anchor.longitude <= b.east + lonM)
          f,
    ];
    _structureMarkers = [
      for (final f in _structuresInView)
        if (!f.hideIcon)
          Marker(
            point: f.anchor,
            width: 44,
            height: 44,
            child: GestureDetector(
              behavior: HitTestBehavior.opaque,
              onTap: () => _showStructureSheet(f),
              child: Center(child: StructureIcon(class_: f.class_)),
            ),
          ),
    ];
  }

  void _showStructureSheet(StructureFeature f) {
    final lines = structureSheetLines(f.props);
    showModalBottomSheet<void>(
      context: context,
      showDragHandle: true,
      builder: (ctx) => SafeArea(
        child: Padding(
          padding: const EdgeInsets.fromLTRB(20, 0, 20, 20),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(children: [
                StructureIcon(class_: f.class_),
                const SizedBox(width: 10),
                Expanded(
                  child: Text(lines.first,
                      style: Theme.of(ctx).textTheme.titleLarge),
                ),
              ]),
              const SizedBox(height: 4),
              for (final l in lines.skip(1))
                Padding(
                  padding: const EdgeInsets.symmetric(vertical: 3),
                  child: Text(l, style: const TextStyle(fontSize: 15)),
                ),
            ],
          ),
        ),
      ),
    );
  }

  // Cached AIS marker layer (D10): rebuilt only when the AIS set or the
  // camera changes, never on the bare 1 Hz state tick, and bounded by a
  // viewport cull + cap so a busy harbour doesn't rebuild hundreds of
  // rotated widgets per second.
  List<Marker> _aisMarkers = const [];
  List<List<LatLng>> _aisProjections = const []; // COG vectors (D2)
  List<List<LatLng>> _aisTracks = const []; // history tracks (D1)
  List<AisBoat>? _aisMarkersFor; // the list identity the cache was built from
  Map<String, List<LatLng>>? _aisTracksForHistory; // history-map identity
  static const int _aisCap = 500;
  static const double _aisMinZoom = 7; // chart gate; heading invisible below

  void _rebuildAisMarkers() {
    final s = widget.state;
    final MapCamera camera;
    try {
      camera = _map.camera;
    } catch (_) {
      return; // map not built yet — the first onPositionChanged re-runs this
    }
    if (camera.zoom < _aisMinZoom) {
      widget.state.aisCulled = s.aisBoats.length;
      widget.state.aisCapped = 0;
      _aisMarkers = const [];
      _aisProjections = const [];
      _aisTracks = const [];
      _aisMarkersFor = s.aisBoats;
      _aisTracksForHistory = s.aisHistory;
      return;
    }
    final result = cullAisTargets(
      boats: s.aisBoats,
      bounds: camera.visibleBounds,
      reference: camera.center,
      // Threatening targets (real upcoming CPA) survive the cap first (D3).
      own: s.position != null
          ? (
              lat: s.position!.latitude,
              lng: s.position!.longitude,
              cogDeg: s.cogDeg,
              spdKn: s.speedKn ?? 0,
            )
          : null,
      cap: _aisCap,
    );
    widget.state.aisCulled = result.culled;
    widget.state.aisCapped = result.capped;
    if (result.capped > 0) {
      debugPrint('AIS cap: drawing ${result.shown.length}, '
          'dropped ${result.capped} beyond cap (+${result.culled} off-screen)');
    }
    _aisMarkers = [
      for (final b in result.shown)
        Marker(
          point: b.location,
          width: 30,
          height: 30,
          child: GestureDetector(
            onTap: () {
              unawaited(widget.connection.fetchAisTrack(b.mmsi));
              showAisDetails(context, b, own: widget.state);
            },
            // Plain map-north angle: markers rotate with the chart already
            // (rotate:false renders inside the rotated map space) — adding
            // the camera rotation double-counted it in course-up.
            child: Transform.rotate(
              angle: b.orientationDeg * math.pi / 180.0,
              child: const Icon(Icons.navigation,
                  color: Colors.cyanAccent, size: 22),
            ),
          ),
        ),
    ];
    // Projection vectors (D2): where each shown target will be in N minutes
    // along its COG at its SOG.
    final projMin = _settings.aisProjectionMin;
    _aisProjections = [
      for (final b in result.shown)
        if (projectionPoints(b.location, b.cogDeg, b.sogKn, projMin)
            case final p?)
          p,
    ];
    // History tracks (D1) for the shown targets only (shares D10's cull).
    _aisTracks = _settings.aisTracksOn
        ? [
            for (final b in result.shown)
              if (s.aisHistory[b.mmsi] case final pts?
                  when pts.length >= 2)
                pts,
          ]
        : const [];
    _aisMarkersFor = s.aisBoats;
    _aisTracksForHistory = s.aisHistory;
  }

  // Touch devices pinch-to-zoom, so the on-screen +/- buttons are redundant
  // there; keep them for mouse/trackpad (desktop, web).
  bool get _isTouch =>
      !kIsWeb &&
      (defaultTargetPlatform == TargetPlatform.iOS ||
          defaultTargetPlatform == TargetPlatform.android);

  // Night mode (L4): red-multiply over the whole chart stack. Rods in the
  // eye are nearly insensitive to red, so a red-scale chart preserves night
  // vision where a dimmed white field would not.
  late bool _nightMode = _settings.nightModeOn;

  void _toggleNightMode() {
    setState(() => _nightMode = !_nightMode);
    _settings.nightModeOn = _nightMode;
  }

  /// Helm keep-awake (L4): applied while this screen exists and the toggle
  /// is on. The OS handles backgrounding; dispose releases it. Failures
  /// (no platform channel under test/headless) must never take the map down.
  void _applyWakelock() {
    unawaited((_settings.keepAwakeOn
            ? WakelockPlus.enable()
            : WakelockPlus.disable())
        .catchError((_) {}));
  }

  @override
  void initState() {
    super.initState();
    widget.state.addListener(_onState);
    AppConfig.tileBase.addListener(_onTileBaseChanged);
    _applyWakelock();
    // Wind was on last session: refetch it once the first frame is up
    // (mobile launches are expensive enough that this is worth persisting
    // even though the web app doesn't).
    if (_settings.windOn) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted && !_wind.on) _toggleWind();
      });
    }
    if (_settings.wavesOn) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted && !_wind.wavesOn) _toggleWaves();
      });
    }
    if (_settings.isobarsOn) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted && !_wind.isobarsOn) _toggleIsobars();
      });
    }
    // Forecast refresh (G2): the minute tick is cheap — shouldRefresh gates
    // the actual network call on age and material movement.
    _forecastTimer = Timer.periodic(
        const Duration(minutes: 1), (_) => _maybeFetchForecast());
    WidgetsBinding.instance.addPostFrameCallback((_) => _maybeFetchForecast());
  }

  @override
  void dispose() {
    unawaited(WakelockPlus.disable().catchError((_) {}));
    _wxPlayTimer?.cancel();
    _forecastTimer?.cancel();
    _persistViewDebounce?.cancel();
    _navaids.dispose();
    _structures.dispose();
    AppConfig.tileBase.removeListener(_onTileBaseChanged);
    widget.state.removeListener(_onState);
    super.dispose();
  }

  /// /app-config moved the tile server (A6): re-resolve the selected base
  /// against the fresh layer list so tile traffic switches hosts live.
  void _onTileBaseChanged() {
    if (!mounted) return;
    setState(() {
      _base = baseLayers.firstWhere((b) => b.id == _base.id,
          orElse: () => baseLayers.first);
    });
  }

  /// Persist the camera after it settles — a debounce, not per-frame writes.
  /// While following, only the zoom is saved: a saved center means "the user
  /// deliberately left the map somewhere" (it also decides whether the next
  /// launch starts suspended), and web clears it on re-anchor the same way.
  void _persistView() {
    _persistViewDebounce?.cancel();
    _persistViewDebounce = Timer(const Duration(seconds: 1), () {
      final c = _map.camera;
      if (!_followBoat) _settings.mapCenter = c.center;
      _settings.mapZoom = c.zoom;
    });
  }

  /// Never trust a null-island fix (web guards this too, isValidCoordinate):
  /// a boat with no GPS reports [0,0] and would yank the chart to the Gulf
  /// of Guinea.
  static bool _validPos(LatLng p) =>
      !(p.latitude == 0 && p.longitude == 0) &&
      p.latitude.abs() <= 90 &&
      p.longitude.abs() <= 180;

  /// Screen offset for the followed boat (J2): centred, or 80% down for
  /// look-ahead. Rotation-aware — flutter_map applies the offset in screen
  /// space, so course-up keeps the look-ahead ahead.
  Offset _followOffset() {
    if (!_settings.boatPositionBottom) return Offset.zero;
    final h = MediaQuery.maybeSizeOf(context)?.height ?? 0;
    return Offset(0, h * 0.3); // center (50%) + 30% = 80% down
  }

  /// Keep the boat anchored while following (J4). Follows the displayed
  /// fix — the phone's when the boat's has gone stale (L5).
  void _followTick() {
    if (!_followBoat) return;
    final pos = widget.state.displayPosition;
    if (pos == null || !_validPos(pos)) return;
    try {
      _map.move(pos, _map.camera.zoom, offset: _followOffset());
    } catch (_) {
      // Map not built yet — the next tick follows.
    }
  }

  /// Resume following (the FAB): clears the persisted center, matching the
  /// web's re-anchor behaviour.
  void _resumeFollow() {
    setState(() => _followBoat = true);
    _settings.mapCenter = null;
    _followTick();
  }

  Future<void> _toggleWind() async {
    // Seed the viewport so arrows show immediately on first load.
    _wind.bounds = _map.camera.visibleBounds;
    _wind.rotationDeg = _rotationDeg;
    setState(() {}); // reflect the spinner
    _settings.windOn = !_wind.on;
    try {
      await _wind.toggle();
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('Wind unavailable: $e')));
    }
    if (mounted) setState(() {});
  }

  /// Toggle the isobar overlay (F4) — same shape as _toggleWind.
  Future<void> _toggleIsobars() async {
    _wind.bounds = _map.camera.visibleBounds;
    _wind.viewZoom = _map.camera.zoom;
    setState(() {});
    try {
      await _wind.toggleIsobars();
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('Isobars unavailable: $e')));
    }
    if (mounted) setState(() {});
  }

  /// Toggle the wave overlay (F3) — same shape as _toggleWind.
  Future<void> _toggleWaves() async {
    _wind.bounds = _map.camera.visibleBounds;
    setState(() {}); // reflect the spinner
    try {
      await _wind.toggleWaves();
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('Waves unavailable: $e')));
    }
    if (mounted) setState(() {});
  }

  Future<void> _selectWaveModel(WeatherModel m) async {
    setState(() {});
    try {
      await _wind.selectWaveModel(m);
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('${m.displayName}: $e')));
    }
    if (mounted) setState(() {});
  }

  // Forecast time-lapse: play steps the forecast hour every ~2.5 s through
  // the 24 h after the anchor (where play was pressed), then loops back —
  // windy-style. Each frame is a real fetch, so a frame that's still
  // loading just holds; pause, weather-off, or leaving the screen stops it.
  bool _wxPlaying = false;
  Timer? _wxPlayTimer;
  int _wxPlayStartFh = 0;

  void _toggleWxPlay() {
    _wxPlayTimer?.cancel();
    _wxPlayTimer = null;
    setState(() => _wxPlaying = !_wxPlaying);
    if (_wxPlaying) {
      _wxPlayStartFh = _wind.fh;
      _wxPlayTimer = Timer.periodic(
          const Duration(milliseconds: 2500), (_) => _wxPlayStep());
    }
  }

  Future<void> _wxPlayStep() async {
    if (!mounted || !_wxPlaying) return;
    if (!(_wind.on || _wind.wavesOn || _wind.isobarsOn)) {
      _toggleWxPlay(); // weather went off — stop the lapse
      return;
    }
    if (_wind.loading || _wind.waveLoading || _wind.isobarLoading) {
      return; // previous frame still fetching — hold this tick
    }
    final m = _wind.model;
    var next = _wind.fh + (m.stepFh > 0 ? m.stepFh : 3);
    if (next > m.maxFh || next > _wxPlayStartFh + 24) next = _wxPlayStartFh;
    await _loadWind(next);
  }

  /// Switch weather models (F2) — the controller persists, reshapes fh and
  /// refetches; failure rolls the selection back and gets a snackbar.
  Future<void> _selectWindModel(WeatherModel m) async {
    setState(() {}); // reflect the spinner
    try {
      await _wind.selectModel(m);
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('${m.displayName}: $e')));
    }
    if (mounted) setState(() {});
  }

  /// Fetch the active weather fields at forecast hour [fh] — the one slider
  /// drives wind and waves together (web parity: one weatherForecastHour).
  Future<void> _loadWind(int fh) async {
    _wind.bounds = _map.camera.visibleBounds;
    _wind.rotationDeg = _rotationDeg;
    setState(() => _wind.loading = true);
    try {
      if (_wind.on) {
        await _wind.load(fh); // clamps fh to the wind model's range
      } else {
        _wind.fh = fh;
      }
      if (_wind.wavesOn) await _wind.loadWaves(_wind.fh);
      if (_wind.isobarsOn) await _wind.loadIsobars(_wind.fh);
    } catch (e) {
      if (!mounted) return;
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text('Weather unavailable: $e')));
    }
    _wind.loading = false;
    if (mounted) setState(() {});
  }

  /// Chart settings dialog: the safe depth (A2 — the single most
  /// safety-relevant chart parameter: solid coral below it, gradient to
  /// white at 2×; empty = the server's configured default) and the track's
  /// depth-colour mode (C2).
  Future<void> _editChartSettings() async {
    final controller = TextEditingController(
        text: _settings.safeDepthFt?.toString() ?? '');
    final tileCache = TileDiskCache.instance;
    var cacheBytes = await tileCache?.usageBytes();
    if (!mounted) return;
    var depthColor = _settings.depthColorTrack;
    var headingOn = _settings.headingLineOn;
    var headingLen = _settings.headingLineLengthNm;
    var boatBottom = _settings.boatPositionBottom;
    var projMin = _settings.aisProjectionMin;
    var aisTracks = _settings.aisTracksOn;
    var webSenders = _settings.webSendersOn;
    var lowData = _settings.lowDataOn;
    var keepAwake = _settings.keepAwakeOn;
    final areaToggles = Map<String, bool>.of(_areaOn);
    final apply = await showDialog<bool>(
      context: context,
      builder: (context) => StatefulBuilder(
        builder: (context, setDialogState) => AlertDialog(
        title: const Text('Chart settings'),
        // The settings list outgrew the dialog box: scroll it, size it to
        // the screen, and don't autofocus the depth field — the keyboard
        // eating half the height is what made it unusable on the phone.
        content: SizedBox(
          width: double.maxFinite,
          child: SingleChildScrollView(
            child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            TextField(
              controller: controller,
              keyboardType: TextInputType.number,
              decoration: const InputDecoration(
                labelText: 'Safe depth (ft)',
                helperText: 'Shades water shallower than your draft.\n'
                    'Empty = server default.',
              ),
            ),
            const SizedBox(height: 8),
            SwitchListTile(
              contentPadding: EdgeInsets.zero,
              title: const Text('Colour track by depth'),
              subtitle: const Text('Shoal water reads red, 10 ft+ green'),
              value: depthColor,
              onChanged: (v) => setDialogState(() => depthColor = v),
            ),
            SwitchListTile(
              contentPadding: EdgeInsets.zero,
              title: const Text('Web sender targets'),
              subtitle: const Text('Positions rebroadcast via the web'),
              value: webSenders,
              onChanged: (v) => setDialogState(() => webSenders = v),
            ),
            SwitchListTile(
              contentPadding: EdgeInsets.zero,
              title: const Text('AIS tracks'),
              subtitle: const Text('History trails behind targets'),
              value: aisTracks,
              onChanged: (v) => setDialogState(() => aisTracks = v),
            ),
            SwitchListTile(
              contentPadding: EdgeInsets.zero,
              title: const Text('Low data mode'),
              subtitle: const Text('Slower polling for metered links'),
              value: lowData,
              onChanged: (v) => setDialogState(() => lowData = v),
            ),
            SwitchListTile(
              contentPadding: EdgeInsets.zero,
              title: const Text('Keep screen awake'),
              subtitle: const Text('Helm mode — never sleeps on the chart'),
              value: keepAwake,
              onChanged: (v) => setDialogState(() => keepAwake = v),
            ),
            SwitchListTile(
              contentPadding: EdgeInsets.zero,
              title: const Text('Heading line'),
              value: headingOn,
              onChanged: (v) => setDialogState(() => headingOn = v),
            ),
            SwitchListTile(
              contentPadding: EdgeInsets.zero,
              title: const Text('Boat low on screen'),
              subtitle: const Text('Look-ahead: boat sits 80% down'),
              value: boatBottom,
              onChanged: (v) => setDialogState(() => boatBottom = v),
            ),
            Row(
              children: [
                const Expanded(child: Text('Heading line length')),
                DropdownButton<int>(
                  value: headingLen,
                  items: [
                    for (final n in headingLineLengthChoices)
                      DropdownMenuItem(value: n, child: Text('$n nm')),
                  ],
                  onChanged: (v) =>
                      setDialogState(() => headingLen = v ?? headingLen),
                ),
              ],
            ),
            if (widget.state.areas.isNotEmpty) ...[
              const Padding(
                padding: EdgeInsets.only(top: 12, bottom: 4),
                child: Align(
                  alignment: Alignment.centerLeft,
                  child: Text('Areas',
                      style: TextStyle(fontWeight: FontWeight.bold)),
                ),
              ),
              for (final a in widget.state.areas)
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  dense: true,
                  title: Text(
                      '${a.folder != null ? '${a.folder} / ' : ''}${a.name}'),
                  subtitle: areaDateSuffix(a.startDate, a.endDate).isEmpty
                      ? null
                      : Text(areaDateSuffix(a.startDate, a.endDate).trim()),
                  value: areaToggles[a.name] ?? a.inSeason,
                  onChanged: (v) =>
                      setDialogState(() => areaToggles[a.name] = v),
                ),
            ],
            Row(
              children: [
                const Expanded(child: Text('Projection vectors')),
                DropdownButton<int>(
                  value: projMin,
                  items: [
                    for (final n in aisProjectionChoices)
                      DropdownMenuItem(value: n, child: Text('$n min')),
                  ],
                  onChanged: (v) =>
                      setDialogState(() => projMin = v ?? projMin),
                ),
              ],
            ),
            // Tile disk cache (L1): usage + clear.
            if (tileCache != null)
              Row(
                children: [
                  Expanded(
                    child: Text('Tile cache: '
                        '${((cacheBytes ?? 0) / (1024 * 1024)).toStringAsFixed(0)}'
                        ' MB of '
                        '${(tileCache.maxBytes / (1024 * 1024)).round()} MB'),
                  ),
                  TextButton(
                    onPressed: () async {
                      await tileCache.clear();
                      cacheBytes = await tileCache.usageBytes();
                      setDialogState(() {});
                    },
                    child: const Text('Clear'),
                  ),
                ],
              ),
          ],
            ),
          ),
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Apply'),
          ),
        ],
        ),
      ),
    );
    if (apply != true || !mounted) return;
    final text = controller.text.trim();
    setState(() {
      // The tile layer's key includes this value, so the chart refetches
      // with the new shading immediately.
      _settings.safeDepthFt = text.isEmpty ? null : int.tryParse(text);
      _settings.depthColorTrack = depthColor;
      _settings.headingLineOn = headingOn;
      _settings.headingLineLengthNm = headingLen;
      _settings.boatPositionBottom = boatBottom;
      _settings.aisProjectionMin = projMin;
      _settings.aisTracksOn = aisTracks;
      _settings.webSendersOn = webSenders;
      _settings.lowDataOn = lowData;
      _settings.keepAwakeOn = keepAwake;
      _areaOn
        ..clear()
        ..addAll(areaToggles);
    });
    _rebuildAisMarkers(); // projection minutes may have changed
    _followTick(); // re-anchor immediately if the screen position changed
    _applyWakelock(); // helm mode may have flipped (L4)
  }

  void _zoom(double delta) {
    final c = _map.camera;
    _map.move(c.center, (c.zoom + delta).clamp(3.0, 20.0));
  }

  void _toggleOrientation() {
    setState(() => _courseUp = !_courseUp);
    _settings.courseUp = _courseUp;
    if (_courseUp) {
      _applyCourseUp();
    } else {
      _map.rotate(0); // snap back to north-up
    }
  }

  /// In course-up mode, rotate the chart so the boat's course points up.
  /// flutter_map's heading-up convention is rotate(-course).
  void _applyCourseUp() {
    final cog = widget.state.cogDeg;
    if (_courseUp && cog != null) _map.rotate(-cog);
  }

  void _onState() {
    // First valid fix while following: jump to a useful zoom, then the
    // follow tick below keeps the boat anchored every update (J4).
    final pos = widget.state.position;
    if (!_followedFirstFix && pos != null && _validPos(pos)) {
      _followedFirstFix = true;
      if (_followBoat && !_restoredView) {
        try {
          _map.move(pos, 13);
        } catch (_) {}
      }
    }
    _applyCourseUp(); // keep the chart aligned as the course changes
    _followTick();
    // The AIS marker cache keys off the list identity: the poll loop swaps
    // in a fresh list per AIS tick, so identical() is a change detector.
    if (!identical(widget.state.aisBoats, _aisMarkersFor) ||
        !identical(widget.state.aisHistory, _aisTracksForHistory)) {
      _rebuildAisMarkers();
    }
    if (mounted) setState(() {});
  }

  /// Night mode (L4): multiply the whole chart stack — tiles, markers AND
  /// the floating controls — by red, turning it red-on-black. Transient
  /// overlays (sheets, dialogs, drawer) render above/outside and stay
  /// normal, which is fine: they're momentary.
  Widget _nightFilter(Widget child) => _nightMode
      ? ColorFiltered(
          colorFilter:
              const ColorFilter.mode(Color(0xFFCC3333), BlendMode.multiply),
          child: child,
        )
      : child;

  // Lets the FlutterMap subtree reparent across the L6 breakpoint (phone
  // stack ↔ tablet row, e.g. on rotation) without losing camera state.
  final GlobalKey _mapKey = GlobalKey();

  @override
  Widget build(BuildContext context) {
    final s = widget.state;
    // One adaptive layout (L6), breakpoint-driven — no forked screens.
    // Phone: full-screen chart, data behind the drawer. ≥840 px (tablet
    // landscape): the drawer's content becomes a persistent side panel.
    // Weather zoom gate (F8): past weatherMaxZoom the 0.25° fields hide and
    // a hint takes the forecast bar's place.
    double viewZoomNow;
    try {
      viewZoomNow = _map.camera.zoom;
    } catch (_) {
      viewZoomNow = _settings.mapZoom ?? 9;
    }
    final weatherZoomOk =
        WindOverlayController.weatherVisibleAtZoom(viewZoomNow);
    final weatherOn = _wind.on || _wind.wavesOn || _wind.isobarsOn;
    return LayoutBuilder(builder: (context, box) {
      // Signed out there is no boat data to fill a side panel with.
      final tablet = box.maxWidth >= 840 && widget.onSignIn == null;
      final bottomLift = MediaQuery.paddingOf(context).bottom +
          (weatherOn && weatherZoomOk
              ? WindForecastBar.liftFor(box.maxWidth)
              : 0);
      final chart = Stack(
        children: [
          FlutterMap(
            key: _mapKey,
            mapController: _map,
            options: MapOptions(
              // Resume the persisted view; Long Island Sound only on a truly
              // fresh install (J6).
              initialCenter:
                  _settings.mapCenter ?? const LatLng(41.3, -72.0),
              initialZoom: _settings.mapZoom ?? 9,
              // No free rotation: chart orientation is only ever north-up or
              // course-up via the toggle, so the two-finger rotate gesture is
              // disabled (an accidental rotate at the helm is disorienting
              // and there'd be no way to know your bearing).
              interactionOptions: const InteractionOptions(
                flags: InteractiveFlag.all & ~InteractiveFlag.rotate,
              ),
              onTap: (_, point) => _onMapTap(point),
              // Long-press adds a waypoint (E1) — deliberately a different
              // gesture from the measure tool's taps so they can't fight.
              onLongPress: (_, point) => _onMapLongPress(point),
              // Suspend follow on a user DRAG only (J4) — not pinch-zoom,
              // which should keep the boat anchored (J2), and not
              // programmatic moves. The web app documents why a
              // center-diff check false-positives here (:1193).
              onMapEvent: (evt) {
                if (!_followBoat) return;
                if (evt.source == MapEventSource.onDrag ||
                    evt.source == MapEventSource.dragStart ||
                    evt.source == MapEventSource.flingAnimationController) {
                  setState(() => _followBoat = false);
                }
              },
              onPositionChanged: (camera, _) {
                _wind.bounds = camera.visibleBounds;
                _wind.viewZoom = camera.zoom;
                _rotationDeg = camera.rotation;
                _wind.rotationDeg = camera.rotation;
                _persistView();
                _rebuildAisMarkers(); // viewport moved → re-cull (D10)
                if (camera.zoom >= navaidMinZoom) {
                  _navaids.viewportChanged(camera.visibleBounds);
                }
                _rebuildNavaidMarkers();
                if (camera.zoom >= structureMinZoom) {
                  _structures.viewportChanged(camera.visibleBounds);
                }
                _rebuildStructureMarkers();
                if (mounted) {
                  if (_wind.on) _wind.rebuildMarkers();
                  setState(() {});
                }
              },
            ),
            children: [
              ...buildMapLayers(
              state: s,
              base: _base,
              windField:
                  (_wind.on && weatherZoomOk) ? _wind.field : null,
              waveField:
                  (_wind.wavesOn && weatherZoomOk) ? _wind.waveField : null,
              isobarLines: (_wind.isobarsOn && weatherZoomOk)
                  ? _wind.isobarLines
                  : const [],
              isobarMarkers: (_wind.isobarsOn && weatherZoomOk)
                  ? _wind.isobarMarkers
                  : const [],
              aisMarkers: _aisMarkers,
              areas: _visibleAreas,
              navaidMarkers: _navaidMarkers,
              structureMarkers: _structureMarkers,
              structures: _structuresInView,
              aisProjections: _aisProjections,
              aisTracks: _aisTracks,
              routePreviews: [
                ..._routePreviews.values,
                if (_trackCandidate case final tc? when tc.length >= 2)
                  (points: tc, color: Colors.tealAccent),
                if (_autoRouteCandidate case final ac? when ac.length >= 2)
                  (points: ac, color: Colors.lightGreenAccent),
              ],
              // Active nav route (E1): boat (fresh fix only) + the chain.
              activeRoutePoints: s.navWaypoints.isEmpty
                  ? const []
                  : [
                      if (s.boatFixFresh && s.position != null) s.position!,
                      for (final w in s.navWaypoints) w.pos,
                    ],
              waypointMarkers: _waypointMarkers(),
              ownProjection: (s.boatFixFresh && s.position != null)
                  ? (projectionPoints(s.position!, s.cogDeg, s.speedKn ?? 0,
                          _settings.aisProjectionMin) ??
                      const [])
                  : const [],
              trackSegments: _trackSegments(),
              // Heading line only off a live BOAT fix — a stale heading off
              // the phone's position would be a lie (L5). Uses the effective
              // heading (COG under way), like the web app.
              headingLine: (_settings.headingLineOn &&
                      s.boatFixFresh &&
                      s.position != null &&
                      s.effectiveHeadingDeg != null)
                  ? headingLinePoints(s.position!, s.effectiveHeadingDeg!,
                      _settings.headingLineLengthNm.toDouble())
                  : const [],
              headingTicks: (_settings.headingLineOn &&
                      s.boatFixFresh &&
                      s.position != null &&
                      s.effectiveHeadingDeg != null)
                  ? headingLineTicks(s.position!, s.effectiveHeadingDeg!,
                      _settings.headingLineLengthNm.toDouble())
                  : const [],
              buildStamp: _settings.buildStamp,
              // Fractional VIEW zoom for the OSM suppression gate (A5) —
              // deliberately not the tile z; see OsmUnderlayTileProvider.
              viewZoom: () {
                try {
                  return _map.camera.zoom;
                } catch (_) {
                  return 0;
                }
              },
              safeDepthFt: _settings.safeDepthFt,
              ),
              // Measure tool overlay (J1): anchor/end pins and the leg.
              if (_measureA != null && _measureB != null)
                PolylineLayer(
                  polylines: [
                    Polyline(
                      points: [_measureA!, _measureB!],
                      color: Colors.yellowAccent,
                      strokeWidth: 2,
                    ),
                  ],
                ),
              if (_measureMode)
                MarkerLayer(
                  markers: [
                    for (final p in [_measureA, _measureB])
                      if (p != null)
                        Marker(
                          point: p,
                          width: 18,
                          height: 18,
                          child: const Icon(Icons.circle,
                              size: 12, color: Colors.yellowAccent),
                        ),
                  ],
                ),
              // Point weather callout (F7): pin dot + readout bubble at the
              // long-pressed spot; any tap dismisses it.
              if (_weatherSample case final ws?)
                MarkerLayer(markers: [
                  Marker(
                    point: ws.point,
                    width: 12,
                    height: 12,
                    child: const Icon(Icons.circle,
                        size: 10, color: Colors.orangeAccent),
                  ),
                  Marker(
                    point: ws.point,
                    width: 190,
                    height: 20.0 * ws.lines.length + 16,
                    // Bubble floats above the sampled point.
                    alignment: const Alignment(0, -1.4),
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                          horizontal: 10, vertical: 6),
                      decoration: BoxDecoration(
                        color: Colors.black.withValues(alpha: 0.8),
                        borderRadius: BorderRadius.circular(8),
                        border: Border.all(color: Colors.orangeAccent),
                      ),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          for (final l in ws.lines)
                            Text(l,
                                style: const TextStyle(
                                    color: Colors.white, fontSize: 12)),
                        ],
                      ),
                    ),
                  ),
                ]),
              MapAttribution(
                  base: _base,
                  liftPx: bottomLift),
              // Scale bar in nm (J7), lifted clear of the wind slider.
              NauticalScalebar(
                  liftPx: bottomLift),
            ],
          ),
          // Top-left: compact connection status.
          SafeArea(
            child: Align(
              alignment: Alignment.topLeft,
              child: Padding(
                padding: const EdgeInsets.all(12),
                child: GestureDetector(
                  onTap: () => Navigator.of(context).push(
                    MaterialPageRoute<void>(
                      builder: (_) => DebugScreen(state: s),
                    ),
                  ),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      StatusChip(
                        state: s,
                        onReconnect: widget.onSignIn != null
                            ? null
                            : widget.connection.reconnectNow,
                      ),
                      // Never a silent substitute (L5): when the marker is
                      // the phone's fix, say so where the status lives.
                      if (s.usingPhoneGps)
                        Container(
                          margin: const EdgeInsets.only(top: 6),
                          padding: const EdgeInsets.symmetric(
                              horizontal: 10, vertical: 4),
                          decoration: BoxDecoration(
                            color: Colors.amber,
                            borderRadius: BorderRadius.circular(12),
                          ),
                          child: const Text(
                            'PHONE GPS',
                            style: TextStyle(
                                color: Colors.black,
                                fontSize: 11,
                                fontWeight: FontWeight.bold),
                          ),
                        ),
                    ],
                  ),
                ),
              ),
            ),
          ),
          // Top-center stack: everything that used to sit here as separate
          // absolutely-positioned chips (and overlapped whenever two were
          // active) now stacks vertically. SOG/COG leads and is ALWAYS
          // visible — the two numbers a helmsman glances at constantly.
          SafeArea(
            child: Align(
              alignment: Alignment.topCenter,
              child: Padding(
                padding: const EdgeInsets.only(top: 12),
                child: Column(
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    SogCogPill(state: s),
                    // Next-waypoint / final ETAs while navigating (E5).
                    if (s.navigating || s.navWaypoints.isNotEmpty) ...[
                      const SizedBox(height: 6),
                      EtaPill(
                        state: s,
                        onTogglePause: widget.connection.navApi == null
                            ? null
                            : () => _navEdit(s.navSuspended
                                ? widget.connection.resumeNav
                                : widget.connection.pauseNav),
                      ),
                    ],
                    if (s.anchor case final a? when a.anchor != null) ...[
                      const SizedBox(height: 6),
                      AnchorChip(status: a, onTap: _openAnchorSheet),
                    ],
                    // Measure readout (J1).
                    if (_measureMode) ...[
                      const SizedBox(height: 6),
                      Container(
                        padding: const EdgeInsets.symmetric(
                            horizontal: 14, vertical: 8),
                        decoration: BoxDecoration(
                          color: Colors.black.withValues(alpha: 0.7),
                          borderRadius: BorderRadius.circular(20),
                          border: Border.all(color: Colors.yellowAccent),
                        ),
                        child: Text(
                          _measureA == null
                              ? 'Measure: tap the start point'
                              : _measureB == null
                                  ? 'Measure: tap the far end'
                                  : measureLabel(_measureA!, _measureB!),
                          style: const TextStyle(
                              color: Colors.yellowAccent,
                              fontWeight: FontWeight.bold),
                        ),
                      ),
                    ],
                    // Auto route armed: the next tap picks the destination.
                    if (_autoRouteArmed) ...[
                      const SizedBox(height: 6),
                      Container(
                        padding: const EdgeInsets.only(left: 14),
                        decoration: BoxDecoration(
                          color: Colors.black.withValues(alpha: 0.7),
                          borderRadius: BorderRadius.circular(20),
                          border: Border.all(color: Colors.lightGreenAccent),
                        ),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            const Text(
                              'Auto route: tap the destination',
                              style: TextStyle(
                                  color: Colors.lightGreenAccent,
                                  fontWeight: FontWeight.bold),
                            ),
                            TextButton(
                              onPressed: () =>
                                  setState(() => _autoRouteArmed = false),
                              child: const Text('Cancel'),
                            ),
                          ],
                        ),
                      ),
                    ],
                    if (_anchorPickFt != null) ...[
                      const SizedBox(height: 6),
                      Container(
                        padding: const EdgeInsets.only(left: 14),
                        decoration: BoxDecoration(
                          color: Colors.black.withValues(alpha: 0.7),
                          borderRadius: BorderRadius.circular(20),
                          border: Border.all(color: Colors.amber),
                        ),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            const Text(
                              'Tap where the anchor is',
                              style: TextStyle(
                                  color: Colors.amber,
                                  fontWeight: FontWeight.bold),
                            ),
                            TextButton(
                              onPressed: () =>
                                  setState(() => _anchorPickFt = null),
                              child: const Text('Cancel'),
                            ),
                          ],
                        ),
                      ),
                    ],
                    // Waypoint move/insert armed (E1): what the next tap does.
                    if (_waypointModeArmed) ...[
                      const SizedBox(height: 6),
                      Container(
                        padding: const EdgeInsets.only(left: 14),
                        decoration: BoxDecoration(
                          color: Colors.black.withValues(alpha: 0.7),
                          borderRadius: BorderRadius.circular(20),
                          border: Border.all(color: Colors.purpleAccent),
                        ),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Text(
                              _movingWaypointId != null
                                  ? 'Tap the waypoint’s new spot'
                                  : 'Tap where to insert the waypoint',
                              style: const TextStyle(
                                  color: Colors.purpleAccent,
                                  fontWeight: FontWeight.bold),
                            ),
                            TextButton(
                              onPressed: () => setState(() {
                                _movingWaypointId = null;
                                _insertBeforeId = null;
                              }),
                              child: const Text('Cancel'),
                            ),
                          ],
                        ),
                      ),
                    ],
                  ],
                ),
              ),
            ),
          ),
          // Top-right: map controls (layer switcher + dashboard opener).
          SafeArea(
            child: Align(
              alignment: Alignment.topRight,
              child: Padding(
                padding: const EdgeInsets.all(12),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.end,
                  children: [
                    LayerSwitcher(
                      current: _base,
                      onChanged: (t) {
                        setState(() => _base = t);
                        _settings.baseLayerId = t.id;
                      },
                    ),
                    const SizedBox(height: 8),
                    MapRoundButton(
                      icon: Icons.search,
                      tooltip: 'Search charts',
                      onTap: _openSearch,
                    ),
                    // Phone only: on tablets the data panel is persistent
                    // (L6), so there's no drawer to open.
                    if (!tablet) ...[
                      const SizedBox(height: 8),
                      MapRoundButton(
                        icon: Icons.dashboard,
                        tooltip: 'Boat data',
                        onTap: () =>
                            _scaffoldKey.currentState?.openEndDrawer(),
                      ),
                    ],
                    const SizedBox(height: 8),
                    MapRoundButton(
                      icon: _courseUp ? Icons.navigation : Icons.explore,
                      tooltip: _courseUp ? 'Course up' : 'North up',
                      active: _courseUp,
                      onTap: _toggleOrientation,
                    ),
                    // One weather button for wind/waves/isobars — three
                    // separate toggles made the column taller than the
                    // screen on small phones.
                    const SizedBox(height: 8),
                    MapMenuButton<String>(
                      icon: Icons.cloud,
                      tooltip: 'Weather overlays',
                      active:
                          _wind.on || _wind.wavesOn || _wind.isobarsOn,
                      busy: _wind.loading ||
                          _wind.waveLoading ||
                          _wind.isobarLoading,
                      itemBuilder: (_) => [
                        CheckedPopupMenuItem(
                            value: 'wind',
                            checked: _wind.on,
                            child: const Text('Wind')),
                        CheckedPopupMenuItem(
                            value: 'waves',
                            checked: _wind.wavesOn,
                            child: const Text('Waves')),
                        CheckedPopupMenuItem(
                            value: 'isobars',
                            checked: _wind.isobarsOn,
                            child: const Text('Isobars')),
                      ],
                      onSelected: (v) => switch (v) {
                        'wind' => _toggleWind(),
                        'waves' => _toggleWaves(),
                        _ => _toggleIsobars(),
                      },
                    ),
                    if (widget.connection.navApi != null) ...[
                      const SizedBox(height: 8),
                      MapRoundButton(
                        icon: Icons.route,
                        tooltip: 'Routes',
                        onTap: _openRoutesSheet,
                      ),
                      const SizedBox(height: 8),
                      MapRoundButton(
                        icon: Icons.alt_route,
                        tooltip: 'Auto route',
                        active: _autoRouteArmed,
                        onTap: () => setState(
                            () => _autoRouteArmed = !_autoRouteArmed),
                      ),
                    ],
                    // Everything used less than once an hour lives in the
                    // overflow menu.
                    const SizedBox(height: 8),
                    MapMenuButton<String>(
                      icon: Icons.more_horiz,
                      tooltip: 'More',
                      active: _measureMode || _nightMode,
                      itemBuilder: (_) => [
                        CheckedPopupMenuItem(
                            value: 'measure',
                            checked: _measureMode,
                            child: const Text('Measure')),
                        CheckedPopupMenuItem(
                            value: 'night',
                            checked: _nightMode,
                            child: const Text('Night mode')),
                        if (widget.connection.hasAnchorAlarm)
                          const PopupMenuItem(
                              value: 'anchor', child: Text('Anchor alarm…')),
                        if (s.cameraNames.isNotEmpty &&
                            widget.connection.robot != null)
                          const PopupMenuItem(
                              value: 'cameras', child: Text('Cameras…')),
                        if (s.tanks.isNotEmpty)
                          const PopupMenuItem(
                              value: 'fuel', child: Text('Fuel…')),
                        const PopupMenuItem(
                            value: 'settings',
                            child: Text('Chart settings…')),
                        if (widget.onSwitchBoat != null)
                          const PopupMenuItem(
                              value: 'switch', child: Text('Switch boat…')),
                        if (widget.onSignIn != null)
                          const PopupMenuItem(
                              value: 'signin', child: Text('Sign in…')),
                        const PopupMenuItem(
                            value: 'about', child: Text('About and privacy')),
                      ],
                      onSelected: (v) {
                        switch (v) {
                          case 'measure':
                            _toggleMeasure();
                          case 'night':
                            _toggleNightMode();
                          case 'settings':
                            _editChartSettings();
                          case 'anchor':
                            unawaited(_openAnchorSheet());
                          case 'cameras':
                            Navigator.of(context).push(
                              MaterialPageRoute<void>(
                                builder: (_) => CameraScreen(
                                  robot: widget.connection.robot!,
                                  names: s.cameraNames,
                                ),
                              ),
                            );
                          case 'fuel':
                            Navigator.of(context).push(
                              MaterialPageRoute<void>(
                                builder: (_) => FuelScreen(
                                  state: widget.state,
                                  history: widget.connection.history,
                                  onReconnect:
                                      widget.connection.reconnectNow,
                                ),
                              ),
                            );
                          case 'switch':
                            widget.onSwitchBoat!();
                          case 'signin':
                            widget.onSignIn!();
                          case 'about':
                            AboutScreen.open(context);
                        }
                      },
                    ),
                  ],
                ),
              ),
            ),
          ),
          // Zoom controls, desktop only (touch pinch-zooms). Bottom-right,
          // NOT center-right: centered they painted over the toolbar's
          // lowest buttons (routes, the ⋯ menu) whenever the window was
          // short — on macOS the ⋯ was literally hidden under the +.
          // Lifted clear of the Follow FAB and the forecast bar.
          if (!_isTouch)
            SafeArea(
              child: Align(
                alignment: Alignment.bottomRight,
                child: Padding(
                  padding: const EdgeInsets.only(right: 12, bottom: 96),
                  child: Column(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      MapRoundButton(
                          icon: Icons.add,
                          tooltip: 'Zoom in',
                          onTap: () => _zoom(1)),
                      const SizedBox(height: 8),
                      MapRoundButton(
                          icon: Icons.remove,
                          tooltip: 'Zoom out',
                          onTap: () => _zoom(-1)),
                    ],
                  ),
                ),
              ),
            ),
          // Wave-height legend (F3), above the forecast bar.
          if (_wind.wavesOn && weatherZoomOk)
            Positioned(
              left: 12,
              bottom: WindForecastBar.liftFor(box.maxWidth),
              child: const SafeArea(child: WaveLegend()),
            ),
          // Zoomed past the weather gate (F8): say why the field is gone
          // rather than silently vanishing.
          if (weatherOn && !weatherZoomOk)
            Positioned(
              left: 12,
              right: 76,
              bottom: 12,
              child: SafeArea(
                child: Center(
                  child: Container(
                    padding: const EdgeInsets.symmetric(
                        horizontal: 14, vertical: 8),
                    decoration: BoxDecoration(
                      color: Colors.black.withValues(alpha: 0.6),
                      borderRadius: BorderRadius.circular(20),
                    ),
                    child: const Text(
                      'Zoom out for weather',
                      style: TextStyle(color: Colors.white, fontSize: 13),
                    ),
                  ),
                ),
              ),
            ),
          // Bottom: forecast-time slider, shown while any weather field is
          // up — one hour drives wind and waves together (web parity).
          if (weatherOn && weatherZoomOk)
            Positioned(
              left: 12,
              right: 76, // clear the center-on-boat FAB
              bottom: 12,
              child: SafeArea(
                child: WindForecastBar(
                  fh: _wind.fh,
                  loading: _wind.loading || _wind.waveLoading,
                  onScrub: (v) => setState(() => _wind.fh = v),
                  onCommit: _loadWind,
                  model: _wind.model,
                  models: _wind.windModels,
                  onModel: _selectWindModel,
                  waveModel: _wind.wavesOn ? _wind.waveModel : null,
                  waveModels: _wind.waveModels,
                  onWaveModel: _selectWaveModel,
                  playing: _wxPlaying,
                  onPlay: _toggleWxPlay,
                ),
              ),
            ),
        ],
      );
      // The charts are light, satellite imagery and night mode are dark.
      final darkMap = _nightMode || _base.id == 'satellite';
      return AnnotatedRegion<SystemUiOverlayStyle>(
        value: darkMap ? SystemUiOverlayStyle.light : SystemUiOverlayStyle.dark,
        child: Scaffold(
        key: _scaffoldKey,
        endDrawer: tablet
            ? null
            : DataDrawer(
                state: s,
                history: widget.connection.history,
                forecast: _forecast.last,
                forecastStale: _forecast.stale),
        body: _nightFilter(!tablet
            ? chart
            : Row(children: [
                Expanded(child: chart),
                SizedBox(
                  width: 360,
                  child: Material(
                    elevation: 8,
                    child: DataPanel(
                        state: s,
                        history: widget.connection.history,
                        forecast: _forecast.last,
                        forecastStale: _forecast.stale),
                  ),
                ),
              ])),
        // The follow affordance (J4): hidden while following (the boat is
        // already anchored); after a drag suspends follow it appears as the
        // way back.
        floatingActionButton: (s.displayPosition == null || _followBoat)
            ? null
            : FloatingActionButton.extended(
                onPressed: _resumeFollow,
                tooltip: 'Resume following the boat',
                icon: const Icon(Icons.my_location),
                label: const Text('Follow'),
              ),
        ),
      );
    });
  }
}
