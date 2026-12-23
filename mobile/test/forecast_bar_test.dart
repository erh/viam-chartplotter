import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:shared_preferences/shared_preferences.dart';
import 'package:viam_chartplotter_mobile/map/wind_overlay.dart';
import 'package:viam_chartplotter_mobile/settings.dart';
import 'package:viam_chartplotter_mobile/weather.dart';

WeatherModel _model(String name, String displayName, String kind) =>
    WeatherModel(
        name: name,
        displayName: displayName,
        kind: kind,
        minFh: 0,
        maxFh: 120,
        stepFh: 3);

void main() {
  final wind = [
    _model('gfs', 'GFS (NOAA global, 0.25 degree)', 'wind'),
    _model('hrrr', 'HRRR (NOAA CONUS, 3 km)', 'wind'),
  ];
  final waves = [
    _model('gfswave', 'GFS Wave (NOAA global)', 'wave'),
    _model('ecwave', 'ECMWF Wave (global)', 'wave'),
  ];

  // Chart widths: small iPhone, iPhone Pro Max, iPad portrait and landscape.
  for (final width in [320.0, 440.0, 1032.0, 1376.0]) {
    for (final withWaves in [false, true]) {
      testWidgets('forecast bar fits a $width px chart, waves $withWaves',
          (tester) async {
        tester.view.physicalSize = Size(width, 900);
        tester.view.devicePixelRatio = 1;
        addTearDown(tester.view.reset);
        await tester.pumpWidget(MaterialApp(
          home: Scaffold(
            body: Stack(children: [
              Positioned(
                left: 12,
                right: WindForecastBar.sideInset - 12,
                bottom: 12,
                child: WindForecastBar(
                  fh: 12,
                  loading: false,
                  onScrub: (_) {},
                  onCommit: (_) {},
                  model: wind.first,
                  models: wind,
                  onModel: (_) {},
                  waveModel: withWaves ? waves.first : null,
                  waveModels: waves,
                  onWaveModel: (_) {},
                  onPlay: () {},
                ),
              ),
            ]),
          ),
        ));
        expect(tester.takeException(), isNull);
        expect(tester.getSize(find.byType(Slider)).width, greaterThan(150));
        expect(find.text('+12h'), findsOneWidget);
        // The scale bar sits this far up; the bar must stay below it.
        expect(tester.getSize(find.byType(WindForecastBar)).height,
            lessThanOrEqualTo(WindForecastBar.liftFor(width)));
      });
    }
  }

  test('version label drops a build number that repeats the version', () async {
    SharedPreferences.setMockInitialValues({});
    final prefs = await SharedPreferences.getInstance();
    Settings.setForTesting(prefs, stamp: '1.0.0+1.0.0');
    expect(Settings.instance.versionLabel, '1.0.0');
    Settings.setForTesting(prefs, stamp: '1.0.0+42');
    expect(Settings.instance.versionLabel, '1.0.0+42');
  });
}
