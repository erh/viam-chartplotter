import 'package:flutter_test/flutter_test.dart';
import 'package:latlong2/latlong.dart';
import 'package:viam_chartplotter_mobile/boat_state.dart';
import 'package:viam_chartplotter_mobile/routes/route_store.dart';
import 'package:viam_chartplotter_mobile/routes/speed_average.dart';

// Port of src/lib/speedAverage.test.ts — keep the cases in sync.

DateTime ms(int t) => DateTime.fromMillisecondsSinceEpoch(t, isUtc: true);

void main() {
  test('window is 10 seconds', () {
    expect(etaSpeedWindow, const Duration(seconds: 10));
  });

  test('is null before any sample', () {
    expect(SpeedAverager().average, isNull);
  });

  test('averages every sample inside the window', () {
    final a = SpeedAverager()
      ..add(ms(0), 4)
      ..add(ms(1000), 6)
      ..add(ms(2000), 8);
    expect(a.average, closeTo(6, 1e-9));
  });

  test('drops samples 10 s or more older than the newest', () {
    final a = SpeedAverager()
      ..add(ms(0), 100) // falls out exactly at t = 10 s
      ..add(ms(5000), 4)
      ..add(ms(10000), 6);
    expect(a.average, closeTo(5, 1e-9));
  });

  test('keeps the last average when the feed pauses', () {
    final a = SpeedAverager()
      ..add(ms(0), 5)
      ..add(ms(1000), 7);
    expect(a.average, closeTo(6, 1e-9));
  });

  test('ignores non-finite readings', () {
    final a = SpeedAverager()
      ..add(ms(0), 5)
      ..add(ms(1000), double.nan)
      ..add(ms(2000), double.infinity);
    expect(a.average, closeTo(5, 1e-9));
  });

  test('starts over when time steps backwards', () {
    final a = SpeedAverager()
      ..add(ms(10000), 100)
      ..add(ms(5000), 4);
    expect(a.average, closeTo(4, 1e-9));
  });

  test('smooths jitter: 1 Hz readings alternating 5/7 kn average 6', () {
    final a = SpeedAverager();
    for (var i = 0; i < 30; i++) {
      a.add(ms(i * 1000), i.isEven ? 5 : 7);
    }
    expect(a.average, closeTo(6, 1e-9));
  });

  group('BoatState ETAs use the 10 s average', () {
    test('route stats time the route at the averaged SOG', () {
      final s = BoatState()
        ..update(position: const LatLng(41.0, -71.0), speedKn: 4)
        ..update(speedKn: 8);
      expect(s.speedKn, 8);
      expect(s.etaSpeedKn, closeTo(6, 1e-9));
      s.setNavStatus(
        [const NavWaypoint(id: 'a', pos: LatLng(41.1, -71.0))],
        suspended: false,
      );
      final st = s.routeStats!;
      expect(st.nextMinutes, closeTo(st.nextNm / 6 * 60, 1e-6));
    });

    test('route sensor ETA uses the averaged closing velocity', () {
      final s = BoatState()
        ..setRoute(wpDistanceM: 3600, wpClosingMs: 1)
        ..setRoute(wpDistanceM: 3600, wpClosingMs: 3);
      // 3600 m at a 2 m/s average = 30 min.
      expect(s.wpEtaMinutes, closeTo(30, 1e-9));
      s.setRoute(wpDistanceM: 3600, wpClosingMs: null);
      expect(s.wpEtaMinutes, isNull);
    });
  });
}
