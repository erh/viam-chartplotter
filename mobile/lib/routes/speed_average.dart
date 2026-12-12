/// Rolling average of speed over ground for ETA math — a port of the web's
/// src/lib/speedAverage.ts (keep the two, and tvOS's SpeedAverager, in sync).
///
/// Raw SOG jitters a knot or two from one reading to the next, which makes a
/// time-to-go / clock ETA jump around every second. ETAs instead use the mean
/// of every sample from the last [etaSpeedWindow]. The window is anchored on
/// the newest sample, not the wall clock, so a feed that pauses keeps its last
/// average instead of going blank.
library;

const Duration etaSpeedWindow = Duration(seconds: 10);

class SpeedAverager {
  SpeedAverager({this.window = etaSpeedWindow});

  final Duration window;
  final List<(DateTime, double)> _samples = [];

  /// Record a speed reading taken at [t]. Non-finite values are ignored.
  void add(DateTime t, double speed) {
    if (!speed.isFinite) return;
    // A clock that steps backwards would leave the window anchored in the
    // future; start over rather than average across the jump.
    if (_samples.isNotEmpty && t.isBefore(_samples.last.$1)) _samples.clear();
    _samples.add((t, speed));
    final cutoff = t.subtract(window);
    while (_samples.isNotEmpty && !_samples.first.$1.isAfter(cutoff)) {
      _samples.removeAt(0);
    }
  }

  /// Mean of the samples in the window, or null before the first sample.
  double? get average {
    if (_samples.isEmpty) return null;
    var sum = 0.0;
    for (final s in _samples) {
      sum += s.$2;
    }
    return sum / _samples.length;
  }

  void clear() => _samples.clear();
}
