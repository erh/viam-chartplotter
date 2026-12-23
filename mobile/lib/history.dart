import 'package:latlong2/latlong.dart';
import 'package:viam_sdk/viam_sdk.dart';

/// How to pull one metric's recorded history out of Viam tabular data: which
/// captured component, which reading field, and how to convert the stored SI
/// value into the app's display unit. Mirrors the web app's per-gauge MQL
/// (src/App.svelte: depthHistoryMQL / seaTempHistoryMQL / getDataViaMQL).
class HistorySpec {
  const HistorySpec(this.component, this.field, this.convert, {this.extraMatch});

  /// Leaf component name (matches tabular data's `component_name`).
  final String component;

  /// Reading key under `data.readings` (e.g. `Depth`, `Level`, `Wind Speed`).
  final String field;

  /// SI-stored value → display unit (m→ft, °C→°F, m/s→kn, …).
  final double Function(double) convert;

  /// Extra `$match` constraints (e.g. wind's ground-referenced Reference).
  final Map<String, dynamic>? extraMatch;
}

/// Backfills the detail graphs from Viam's tabular data store so opening a
/// graph shows real recorded history, not just what the app has sampled live
/// since launch. Only available on the logged-in path (needs the cloud
/// [DataClient] + the machine's cloud identity); degrades to live-only when
/// null.
class HistoryService {
  HistoryService({
    required this.dataClient,
    required this.orgId,
    required this.locationId,
    required this.robotId,
    required Map<String, HistorySpec> specs,
    this.positionComponents = const [],
    this.owners = const {},
  }) : _specs = specs;

  final DataClient dataClient;
  final String orgId;
  final String locationId;
  final String robotId;
  final Map<String, HistorySpec> _specs;

  /// The machine each component (by leaf name) lives on. A component on a
  /// remote is captured by the remote's machine, so its data is filed under
  /// that machine's ids, not ours (web dataClientForComponent). Components
  /// not listed use this machine's.
  final Map<String, CloudMetadata> owners;

  String _orgFor(String comp) => owners[comp]?.primaryOrgId ?? orgId;

  Map<String, dynamic> _matchFor(String comp) => {
        'location_id': owners[comp]?.locationId ?? locationId,
        'robot_id': owners[comp]?.machineId ?? robotId,
        'component_name': comp,
      };

  /// Movement-sensor leaf names whose Position captures may hold the
  /// recorded track (C3/E3): the configured/chosen sensor first, then every
  /// alternate — the web app's movementSensorAlternates, which is how a
  /// renamed GPS component still resolves history. The first name that
  /// returns data is remembered and tried first afterwards.
  final List<String> positionComponents;
  String? _positionComponentInUse;

  bool hasMetric(String metric) => _specs.containsKey(metric);

  bool get hasTrackWindow => positionComponents.isNotEmpty && orgId.isNotEmpty;

  /// The recorded track for an explicit [t0, t1] window (web
  /// fetchTrackWindow): bucketed Position captures, chronological, with
  /// their capture times (C3's seeding needs the timestamps; E3 drops them).
  /// The hot store only retains ~recent data, so it's only asked when the
  /// window's NEWEST edge is within ~2 days — an older window goes straight
  /// to cold — and an empty hot answer falls back to cold (the window's
  /// tail may already have aged out).
  Future<List<({DateTime t, LatLng p})>> fetchTrackWindow(
      DateTime t0, DateTime t1) async {
    if (!hasTrackWindow) return const [];
    final inUse = _positionComponentInUse;
    final candidates = [
      if (inUse != null) inUse,
      for (final n in positionComponents)
        if (n != inUse) n,
    ];
    for (final comp in candidates) {
      final rows = await _fetchTrackWindowNamed(comp, t0, t1);
      if (rows.isNotEmpty) {
        _positionComponentInUse = comp;
        return rows;
      }
    }
    return const [];
  }

  Future<List<({DateTime t, LatLng p})>> _fetchTrackWindowNamed(
      String comp, DateTime t0, DateTime t1) async {
    final windowMs = t1.difference(t0).inMilliseconds;
    if (windowMs <= 0) return const [];
    // ~2000 raw fixes across the window; simplify cuts from there.
    final bucketMs = (windowMs / 2000).clamp(1000, 3600000).round();

    final pipeline = <Map<String, dynamic>>[
      {
        r'$match': {
          ..._matchFor(comp),
          'method_name': 'Position',
          'time_received': {r'$gte': t0.toUtc(), r'$lte': t1.toUtc()},
        }
      },
      // Newest-first so $first picks the latest fix in each bucket (web).
      {
        r'$sort': {'time_received': -1}
      },
      {
        r'$group': {
          '_id': {
            r'$floor': {
              r'$divide': [
                {r'$toLong': r'$time_received'},
                bucketMs,
              ]
            }
          },
          'ts': {r'$min': r'$time_received'},
          'pos': {r'$first': r'$data'},
        }
      },
      {
        r'$sort': {'ts': 1}
      },
    ];

    final hotEligible =
        t1.isAfter(DateTime.now().subtract(const Duration(days: 2)));
    var rows = hotEligible
        ? await _run(comp, pipeline, hot: true)
        : const <Map<String, dynamic>>[];
    if (rows.isEmpty) rows = await _run(comp, pipeline, hot: false);

    final out = <({DateTime t, LatLng p})>[];
    for (final r in rows) {
      final ts = _asDate(r['ts']);
      final pos = r['pos'];
      final coord = pos is Map ? pos['coordinate'] : null;
      final lat = coord is Map ? coord['latitude'] : null;
      final lng = coord is Map ? coord['longitude'] : null;
      if (ts != null && lat is num && lng is num) {
        out.add((t: ts.toLocal(), p: LatLng(lat.toDouble(), lng.toDouble())));
      }
    }
    out.sort((a, b) => a.t.compareTo(b.t));
    return out;
  }

  /// Fetch bucketed history for [metric] over the trailing [window], in
  /// chronological order and already unit-converted. Returns an empty list on
  /// any failure or when the metric has no capture spec — callers fall back to
  /// the live in-memory series.
  Future<List<({DateTime t, double v})>> fetch(
      String metric, Duration window) async {
    final spec = _specs[metric];
    if (spec == null || orgId.isEmpty) return const [];

    final start = DateTime.now().toUtc().subtract(window);
    // ~240 points across the window, whatever its length.
    final bucketMs = (window.inMilliseconds / 240).clamp(1000, 3600000).round();
    final fieldPath = '\$data.readings.${spec.field}';

    final match = <String, dynamic>{
      ..._matchFor(spec.component),
      'method_name': 'Readings',
      'time_received': {r'$gte': start},
    };
    if (spec.extraMatch != null) match.addAll(spec.extraMatch!);

    final pipeline = <Map<String, dynamic>>[
      {r'$match': match},
      {
        r'$group': {
          '_id': {
            r'$floor': {
              r'$divide': [
                {r'$toLong': r'$time_received'},
                bucketMs,
              ]
            }
          },
          'ts': {r'$min': r'$time_received'},
          'v': {r'$avg': fieldPath},
        }
      },
      {
        r'$sort': {'ts': 1}
      },
    ];

    // Recent windows live in the hot store; older ones only in cold. Try hot
    // first, fall back to cold when it comes back empty (mirrors the web app).
    var rows = await _run(spec.component, pipeline, hot: true);
    if (rows.isEmpty) {
      rows = await _run(spec.component, pipeline, hot: false);
    }

    final out = <({DateTime t, double v})>[];
    for (final r in rows) {
      final ts = _asDate(r['ts']);
      final v = r['v'];
      if (ts != null && v is num) {
        out.add((t: ts.toLocal(), v: spec.convert(v.toDouble())));
      }
    }
    out.sort((a, b) => a.t.compareTo(b.t));
    return out;
  }

  Future<List<Map<String, dynamic>>> _run(
      String comp, List<Map<String, dynamic>> pipeline,
      {required bool hot}) async {
    try {
      return await dataClient.tabularDataByMql(_orgFor(comp), pipeline,
          useRecentData: hot);
    } catch (_) {
      return const [];
    }
  }

  static DateTime? _asDate(dynamic v) {
    if (v is DateTime) return v;
    if (v is String) return DateTime.tryParse(v);
    if (v is int) return DateTime.fromMillisecondsSinceEpoch(v, isUtc: true);
    return null;
  }
}
