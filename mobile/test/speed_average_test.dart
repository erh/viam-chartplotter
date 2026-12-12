import 'package:flutter_test/flutter_test.dart';
import 'package:latlong2/latlong.dart';
import 'package:viam_chartplotter_mobile/boat_state.dart';
import 'package:viam_chartplotter_mobile/routes/route_store.dart';
import 'package:viam_chartplotter_mobile/routes/speed_average.dart';

// Port of src/lib/speedAverage.test.ts — keep the cases in sync.

DateTime sec(int t) =>
    DateTime.fromMillisecondsSinceEpoch(t * 1000, isUtc: true);

// One reading per second from [from] to [secs] (inclusive).
void feed(SpeedAverager a, int secs, double Function(int i) v, [int from = 0]) {
  for (var i = from; i <= secs; i++) {
    a.add(sec(i), v(i));
  }
}

const s10 = Duration(seconds: 10);
const s30 = Duration(seconds: 30);
const s60 = Duration(seconds: 60);

void main() {
  test('etaWindow: 10 s under an hour, 30 s under 12 h, 60 s beyond', () {
    expect(etaWindow(5), s10);
    expect(etaWindow(59.9), s10);
    expect(etaWindow(60), s30);
    expect(etaWindow(12 * 60 - 1), s30);
    expect(etaWindow(12 * 60), s60);
    expect(etaWindow(double.infinity), s60);
  });

  group('SpeedAverager', () {
    test('is null before any sample', () {
      expect(SpeedAverager().average(), isNull);
    });

    test('is null until readings span 10 s', () {
      final a = SpeedAverager();
      feed(a, 9, (_) => 6);
      expect(a.warm, isFalse);
      expect(a.average(), isNull);
      a.add(sec(10), 6);
      expect(a.warm, isTrue);
      expect(a.average(), closeTo(6, 1e-9));
    });

    test('averages only the requested window', () {
      final a = SpeedAverager();
      feed(a, 60, (i) => i <= 30 ? 2 : 8);
      expect(a.average(s10), closeTo(8, 1e-9));
      expect(a.average(s30), closeTo(8, 1e-9));
      expect(a.average(s60), closeTo(5, 1e-9));
    });

    test('uses what it has when the window is longer than the history', () {
      final a = SpeedAverager();
      feed(a, 10, (i) => i.isEven ? 5 : 7);
      expect(a.average(s60), closeTo((6 * 5 + 5 * 7) / 11, 1e-9));
    });

    test('ignores non-finite readings', () {
      final a = SpeedAverager();
      feed(a, 10, (_) => 5);
      a
        ..add(sec(11), double.nan)
        ..add(sec(12), double.infinity);
      expect(a.average(), closeTo(5, 1e-9));
    });

    test('starts over (and warms up again) when time steps backwards', () {
      final a = SpeedAverager();
      feed(a, 20, (_) => 100);
      a.add(sec(5), 4);
      expect(a.average(), isNull);
      feed(a, 15, (_) => 4, 6);
      expect(a.average(), closeTo(4, 1e-9));
    });

    test('smooths jitter: 1 Hz readings alternating 5/7 kn average 6', () {
      final a = SpeedAverager();
      feed(a, 29, (i) => i.isEven ? 5 : 7);
      expect(a.average(), closeTo(6, 1e-9));
    });
  });

  group('etaMinutes', () {
    double Function(double) minutesFor(double nm) => (v) => nm / v * 60;

    test('is null while warming up or stopped', () {
      final a = SpeedAverager();
      feed(a, 5, (_) => 6);
      expect(etaMinutes(a, minutesFor(3), 0.1), isNull);
      final b = SpeedAverager();
      feed(b, 20, (_) => 0.05);
      expect(etaMinutes(b, minutesFor(3), 0.1), isNull);
    });

    // 2 kn for the first 30 s, then 8 kn: the 10 s and 30 s windows see 8 kn,
    // the 60 s window sees 5 kn.
    final a = SpeedAverager();
    feed(a, 60, (i) => i <= 30 ? 2 : 8);

    test('short trip (< 1 h) uses the 10 s window', () {
      expect(etaMinutes(a, minutesFor(4), 0.1), closeTo(30, 1e-6));
    });

    test('medium trip (< 12 h) uses the 30 s window', () {
      expect(etaMinutes(a, minutesFor(40), 0.1), closeTo(300, 1e-6));
    });

    test('long trip (12 h+) uses the 60 s window', () {
      expect(etaMinutes(a, minutesFor(120), 0.1), closeTo(24 * 60, 1e-6));
    });
  });

  group('BoatState ETAs', () {
    test('route stats are blank until 10 s of readings, then averaged', () {
      final s = BoatState()
        ..update(position: const LatLng(41.0, -71.0), speedKn: 6)
        ..setNavStatus([
          const NavWaypoint(id: 'a', pos: LatLng(41.1, -71.0)),
        ], suspended: false);
      expect(s.etaSpeedKn, isNull);
      expect(s.routeStats!.nextMinutes, isNull);
      // BoatState stamps readings with DateTime.now(), so warm-up is real
      // time; feed the averager directly to stand in for 10 s of polls.
      s.etaSpeedForTest.clear();
      for (var i = 0; i <= 10; i++) {
        s.etaSpeedForTest.add(sec(i), i.isEven ? 5 : 7);
      }
      // A short leg → 10 s window: t = 1..10, five 5s and five 7s.
      final st = s.routeStats!;
      expect(s.etaSpeedKn, closeTo(6, 1e-9));
      expect(st.nextMinutes, closeTo(st.nextNm / 6 * 60, 1e-6));
    });

    test('route sensor ETA uses the averaged closing velocity', () {
      final s = BoatState()..setRoute(wpDistanceM: 3600, wpClosingMs: 1);
      expect(s.wpEtaMinutes, isNull); // warming up
      s.etaClosingForTest.clear();
      for (var i = 0; i <= 10; i += 5) {
        s.etaClosingForTest.add(sec(i), i == 5 ? 3 : 2); // 2, 3, 2 m/s
      }
      // Rough ETA < 1 h → 10 s window, which holds t = 5 and 10: 2.5 m/s.
      expect(s.wpEtaMinutes, closeTo(3600 / 2.5 / 60, 1e-9));
      s.setRoute(wpDistanceM: 3600, wpClosingMs: null);
      expect(s.wpEtaMinutes, isNull);
    });
  });
}
