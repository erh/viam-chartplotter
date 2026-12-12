/// Rolling average of speed for ETA math — a port of the web's
/// src/lib/speedAverage.ts (keep the two, and tvOS's SpeedAverager, in sync).
///
/// Raw SOG jitters a knot or two from one reading to the next, which makes a
/// time-to-go / clock ETA jump around every second. ETAs instead use the mean
/// of recent samples, over a window that grows with the trip:
///
///   rough ETA < 1 h   → 10 s window
///   rough ETA < 12 h  → 30 s window
///   otherwise         → 60 s window
///
/// "Rough ETA" is the ETA at the 10 s average. Until 10 s of readings have
/// arrived there is no ETA at all (null, shown as "—"): one or two readings
/// are exactly the jitter we're trying to hide. Past that warm-up, a longer
/// window uses whatever history it has, up to its full length.
///
/// Windows are anchored on the newest sample, not the wall clock, so a feed
/// that pauses keeps its last average instead of going blank.
library;

const Duration etaWarmup = Duration(seconds: 10);
const Duration etaMaxWindow = Duration(seconds: 60);

/// Averaging window for an ETA of roughly [roughMinutes].
Duration etaWindow(double roughMinutes) {
  if (roughMinutes < 60) return const Duration(seconds: 10);
  if (roughMinutes < 12 * 60) return const Duration(seconds: 30);
  return const Duration(seconds: 60);
}

class SpeedAverager {
  final List<(DateTime, double)> _samples = [];
  DateTime? _first;

  /// Record a speed reading taken at [t]. Non-finite values are ignored.
  void add(DateTime t, double speed) {
    if (!speed.isFinite) return;
    // A clock that steps backwards would leave the window anchored in the
    // future; start over rather than average across the jump.
    if (_samples.isNotEmpty && t.isBefore(_samples.last.$1)) clear();
    _first ??= t;
    _samples.add((t, speed));
    final cutoff = t.subtract(etaMaxWindow);
    while (_samples.isNotEmpty && !_samples.first.$1.isAfter(cutoff)) {
      _samples.removeAt(0);
    }
  }

  /// True once readings span the warm-up period.
  bool get warm =>
      _samples.isNotEmpty &&
      _first != null &&
      _samples.last.$1.difference(_first!) >= etaWarmup;

  /// Mean of the samples within [window] of the newest, or null while still
  /// warming up.
  double? average([Duration window = etaWarmup]) {
    if (!warm) return null;
    final cutoff = _samples.last.$1.subtract(window);
    var sum = 0.0;
    var n = 0;
    for (final s in _samples) {
      if (!s.$1.isAfter(cutoff)) continue;
      sum += s.$2;
      n++;
    }
    return n > 0 ? sum / n : null;
  }

  void clear() {
    _samples.clear();
    _first = null;
  }
}

/// ETA in minutes using the scaled window. [minutesAt] turns a speed into
/// minutes to go (e.g. `(v) => nm / v * 60`); speeds at or below [minSpeed]
/// mean "not really moving" and give null.
double? etaMinutes(
  SpeedAverager avg,
  double Function(double speed) minutesAt,
  double minSpeed,
) {
  final base = avg.average(etaWarmup);
  if (base == null || base <= minSpeed) return null;
  final v = avg.average(etaWindow(minutesAt(base))) ?? base;
  return v > minSpeed ? minutesAt(v) : null;
}
