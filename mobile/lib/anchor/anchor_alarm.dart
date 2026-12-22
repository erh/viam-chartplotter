import 'package:latlong2/latlong.dart';

// Port of the web's src/lib/anchorAlarm.ts — keep the two in sync. The
// erh:viam-chartplotter:anchor-alarm sensor's readings: metres on the wire,
// feet on screen.

const double _feetPerMetre = 3.28084;

/// The sensor is found by name, with the same pattern as the web app.
final RegExp anchorAlarmName =
    RegExp(r'\banchor[-_ ]?alarm$', caseSensitive: false);

class AnchorStatus {
  const AnchorStatus({
    required this.alarm,
    required this.reason,
    this.anchor,
    this.radiusM,
    this.distanceM,
    this.maxDistanceM,
  });

  final bool alarm;
  final String reason;

  /// The dropped anchor; null (with [radiusM]) when the alarm isn't set.
  final LatLng? anchor;
  final double? radiusM;

  /// Null until the sensor has had a GPS fix.
  final double? distanceM;
  final double? maxDistanceM;
}

/// The status in a set of readings, or null if they aren't an anchor alarm's.
AnchorStatus? parseAnchorReadings(Map<String, dynamic> r) {
  final armed = r['armed'];
  if (armed is! bool) return null;
  double? number(String key) => switch (r[key]) {
        final num v => v.toDouble(),
        _ => null,
      };
  final lat = number('anchor_latitude');
  final lng = number('anchor_longitude');
  return AnchorStatus(
    alarm: r['alarm'] == true,
    reason: r['reason']?.toString() ?? '',
    anchor: armed && lat != null && lng != null ? LatLng(lat, lng) : null,
    radiusM: armed ? number('radius_m') : null,
    distanceM: number('distance_m'),
    maxDistanceM: number('max_distance_m'),
  );
}

int metresToFeet(double m) => (m * _feetPerMetre).round();

double feetToMetres(num ft) => ft / _feetPerMetre;

String anchorAlarmText(AnchorStatus s) {
  if (s.reason == 'no_gps') return 'ANCHOR ALARM: no GPS position';
  final d = s.distanceM, r = s.radiusM;
  if (d == null || r == null) return 'ANCHOR ALARM';
  return 'ANCHOR ALARM: ${metresToFeet(d)} ft from the anchor '
      '(limit ${metresToFeet(r)} ft)';
}
