import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:shared_preferences/shared_preferences.dart';
import 'package:viam_chartplotter_mobile/about_screen.dart';
import 'package:viam_chartplotter_mobile/auth/viam_session.dart';
import 'package:viam_chartplotter_mobile/boat_state.dart';
import 'package:viam_chartplotter_mobile/map/map_attribution.dart';
import 'package:viam_chartplotter_mobile/map_screen.dart';
import 'package:viam_chartplotter_mobile/screens/login_screen.dart';
import 'package:viam_chartplotter_mobile/settings.dart';
import 'package:viam_chartplotter_mobile/tile_sources.dart';
import 'package:viam_chartplotter_mobile/viam_connection.dart';

// App Store guidelines 5.1.1(i) and (v): the chart opens without an account,
// and the privacy policy is reachable signed in or out.

Future<void> _settings() async {
  SharedPreferences.setMockInitialValues({});
  Settings.setForTesting(await SharedPreferences.getInstance());
}

void main() {
  testWidgets('login screen offers the chart and the privacy policy',
      (tester) async {
    await _settings();
    var browsed = 0;
    await tester.pumpWidget(MaterialApp(
      home: LoginScreen(
          session: ViamSession(), onBrowseCharts: () => browsed++),
    ));
    await tester.tap(find.text('View charts without signing in'));
    expect(browsed, 1);

    await tester.tap(find.text('About and privacy'));
    await tester.pumpAndSettle();
    expect(find.byType(AboutScreen), findsOneWidget);
    expect(find.text('Privacy policy'), findsOneWidget);
    expect(find.text('Delete your Viam account'), findsOneWidget);
  });

  testWidgets('signed-out chart offers sign in, not reconnect or switch boat',
      (tester) async {
    await _settings();
    final state = BoatState()..setStatus('Charts only');
    var signIn = 0;
    await tester.pumpWidget(MaterialApp(
      home: MapScreen(
        state: state,
        connection: ViamConnection(state),
        onSignIn: () => signIn++,
      ),
    ));
    await tester.pump();
    expect(find.byTooltip('Reconnect now'), findsNothing);

    await tester.tap(find.byType(PopupMenuButton<String>).last);
    await tester.pumpAndSettle();
    expect(find.text('Switch boat…'), findsNothing);
    await tester.tap(find.text('Sign in…'));
    await tester.pumpAndSettle();
    expect(signIn, 1);
  });

  test('every base layer credits its map data', () {
    final credits = {
      for (final b in baseLayersFor('https://tiles.example'))
        b.id: mapAttributionFor(b)
    };
    expect(credits['satellite'], contains('Esri'));
    expect(credits['osm'], contains('OpenStreetMap'));
    expect(credits['checkmate'], contains('OpenStreetMap'));
  });
}
