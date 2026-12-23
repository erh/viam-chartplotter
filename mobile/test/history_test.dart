import 'package:flutter_test/flutter_test.dart';
import 'package:viam_chartplotter_mobile/history.dart';
import 'package:viam_sdk/viam_sdk.dart';

class _FakeData implements DataClient {
  final calls = <(String, Map)>[];

  @override
  dynamic noSuchMethod(Invocation i) {
    final [String org, List pipeline, ...] = i.positionalArguments;
    calls.add((org, (pipeline.first as Map)[r'$match'] as Map));
    return Future.value(<Map<String, dynamic>>[
      {
        'ts': DateTime.now(),
        'v': 2,
        'pos': {
          'coordinate': {'latitude': 18.3, 'longitude': -64.9}
        },
      }
    ]);
  }
}

void main() {
  test('history is read from the machine that owns the component', () async {
    final data = _FakeData();
    final h = HistoryService(
      dataClient: data,
      orgId: 'org',
      locationId: 'loc',
      robotId: 'host',
      specs: {
        'depth': HistorySpec('depth', 'Depth', (v) => v),
        'wind': HistorySpec('wind', 'Wind Speed', (v) => v),
      },
      positionComponents: const ['garmin'],
      owners: {
        for (final n in ['garmin', 'depth'])
          n: CloudMetadata(
              primaryOrgId: 'org2', locationId: 'loc2', machineId: 'remote'),
      },
    );

    final now = DateTime.now();
    final track =
        await h.fetchTrackWindow(now.subtract(const Duration(days: 1)), now);
    expect(track, hasLength(1));
    await h.fetch('depth', const Duration(hours: 1));
    await h.fetch('wind', const Duration(hours: 1));

    final [gps, depth, wind] = data.calls;
    for (final (org, match) in [gps, depth]) {
      expect(org, 'org2');
      expect(match['location_id'], 'loc2');
      expect(match['robot_id'], 'remote');
    }
    expect(gps.$2['component_name'], 'garmin');
    expect(wind.$1, 'org');
    expect(wind.$2['robot_id'], 'host');
  });
}
