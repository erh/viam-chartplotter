import 'package:viam_chartplotter_mobile/anchor/anchor_alarm.dart';
import 'package:viam_chartplotter_mobile/anchor/anchor_chip.dart';
import 'package:viam_chartplotter_mobile/anchor/anchor_sheet.dart';
import 'package:viam_chartplotter_mobile/boat_state.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:latlong2/latlong.dart';

// Parsing and text cases ported from src/lib/anchorAlarm.test.ts — keep the
// two in sync.

const dragging = <String, dynamic>{
  'armed': true,
  'alarm': true,
  'reason': 'outside_radius',
  'gps_ok': true,
  'anchor_latitude': 41,
  'anchor_longitude': -71,
  'radius_m': 50,
  'distance_m': 80,
  'max_distance_m': 85,
};
const off = <String, dynamic>{'armed': false, 'alarm': false, 'reason': ''};

void main() {
  group('parseAnchorReadings', () {
    test('reads a set alarm', () {
      final s = parseAnchorReadings(dragging)!;
      expect(s.alarm, isTrue);
      expect(s.reason, 'outside_radius');
      expect(s.anchor, const LatLng(41, -71));
      expect(s.radiusM, 50);
      expect(s.distanceM, 80);
      expect(s.maxDistanceM, 85);
    });
    test("has no anchor when it isn't set", () {
      final s = parseAnchorReadings(off)!;
      expect(s.anchor, isNull);
      expect(s.alarm, isFalse);
    });
    test("rejects some other sensor's readings", () {
      expect(parseAnchorReadings({'Depth': 3}), isNull);
      expect(parseAnchorReadings({}), isNull);
    });
  });

  test('alarm text says how far the boat is, or that GPS is lost', () {
    expect(anchorAlarmText(parseAnchorReadings(dragging)!),
        'ANCHOR ALARM: 262 ft from the anchor (limit 164 ft)');
    expect(
        anchorAlarmText(
            parseAnchorReadings({...dragging, 'reason': 'no_gps'})!),
        'ANCHOR ALARM: no GPS position');
  });

  test('feet survive the round trip through metres', () {
    for (final ft in [20, 150, 333]) {
      expect(metresToFeet(feetToMetres(ft)), ft);
    }
  });

  test('finds the sensor by the same names as the web app', () {
    for (final n in ['anchor-alarm', 'main:Anchor_Alarm', 'anchoralarm']) {
      expect(anchorAlarmName.hasMatch(n), isTrue, reason: n);
    }
    for (final n in ['anchor-light', 'anchor-alarm-2', 'alarm']) {
      expect(anchorAlarmName.hasMatch(n), isFalse, reason: n);
    }
  });

  group('AnchorSheet', () {
    late BoatState state;
    late List<Map<String, dynamic>> sent;
    int? picked;

    Future<void> open(WidgetTester tester, Map<String, dynamic> readings,
        {bool fail = false}) async {
      state = BoatState()..setAnchor(parseAnchorReadings(readings));
      sent = [];
      picked = null;
      await tester.pumpWidget(MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () async => picked = await showModalBottomSheet<int>(
                context: context,
                builder: (_) => AnchorSheet(
                  state: state,
                  send: (cmd) async {
                    if (fail) throw StateError('no GPS');
                    sent.add(cmd);
                  },
                ),
              ),
              child: const Text('open'),
            ),
          ),
        ),
      ));
      await tester.tap(find.text('open'));
      await tester.pumpAndSettle();
    }

    testWidgets('drops the anchor at the boat', (tester) async {
      await open(tester, off);
      expect(find.text('Not set.'), findsOneWidget);
      await tester.enterText(find.byType(TextField), '200');
      await tester.pump();
      await tester.tap(find.text('Anchor is here'));
      await tester.pumpAndSettle();
      final args = sent.single['set_anchor'] as Map;
      expect(args.keys, ['radius_m']);
      expect(args['radius_m'], closeTo(60.96, 0.01));
    });

    testWidgets('hands the radius back to place it on the chart',
        (tester) async {
      await open(tester, off);
      await tester.tap(find.text('Pick on chart'));
      await tester.pumpAndSettle();
      expect(picked, 150);
      expect(sent, isEmpty);
    });

    testWidgets('changes the radius and turns the alarm off', (tester) async {
      await open(tester, dragging);
      expect(find.text('Dragging: outside the circle'), findsOneWidget);
      expect(find.text('Save'), findsNothing);
      await tester.enterText(find.byType(TextField), '300');
      await tester.pump();
      await tester.tap(find.text('Save'));
      await tester.pumpAndSettle();
      expect(sent.single['set_radius'], closeTo(91.44, 0.01));
      await tester.tap(find.text('Turn off'));
      await tester.pumpAndSettle();
      expect(sent.last, {'clear_anchor': true});
    });

    testWidgets('blocks a bad radius and shows a refusal', (tester) async {
      await open(tester, off, fail: true);
      await tester.enterText(find.byType(TextField), '5');
      await tester.pump();
      expect(find.text('20 to 6500'), findsOneWidget);
      await tester.tap(find.text('Anchor is here'));
      await tester.enterText(find.byType(TextField), '100');
      await tester.pump();
      await tester.tap(find.text('Anchor is here'));
      await tester.pumpAndSettle();
      expect(find.textContaining('no GPS'), findsOneWidget);
    });
  });

  testWidgets('the chip shows distance, then the alarm', (tester) async {
    Future<void> show(Map<String, dynamic> r) => tester.pumpWidget(MaterialApp(
          home: Center(
              child: AnchorChip(status: parseAnchorReadings(r)!, onTap: () {})),
        ));
    await show({...dragging, 'alarm': false, 'reason': '', 'distance_m': 20});
    expect(find.text('66 of 164 ft'), findsOneWidget);
    await show(dragging);
    expect(find.textContaining('ANCHOR ALARM'), findsOneWidget);
  });
}
