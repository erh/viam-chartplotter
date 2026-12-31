import 'dart:math' as math;

/// Where the NOAA ENC chart is known to cover a tile, so the under-chart OSM
/// fallback fetch can be skipped. Ported from the web app
/// (src/lib/encCoverage.ts, tests in encCoverage.test.ts) — keep in sync.
///
/// These rectangles must be CONSERVATIVE: a tile wrongly counted as covered
/// loses its OSM fallback, and wherever the chart tile then comes back
/// transparent (no ENC cells: foreign waters, or inland) the map is blank.
/// A tile wrongly left out only costs one extra OSM request under an opaque
/// chart. So each box holds only US waters and coast, clear of neighbouring
/// countries (BVI, Bahamas, Cuba, Mexico, Canada, Russia, Samoa). Tiles only
/// partly inside a box (edges) still load OSM. `[lonW, latS, lonE, latN]`.
const List<List<double>> usEncCoverage = [
  // CONUS, coast only (inland has no ENC cells)
  [-126, 32.6, -117, 48.2], // West coast, Mexico border to Juan de Fuca
  [-123, 47, -122, 48.95], //  Puget Sound (east of the Canadian Gulf Islands)
  [-97.6, 26, -79.5, 30.8], // Gulf coast + north/central Florida (Rio Grande up)
  [-83.2, 24.3, -80.1, 26], // South Florida + Keys (clear of Cuba and Bahamas)
  [-81.6, 30.8, -75, 36.6], // Southeast Atlantic, Georgia to Cape Hatteras
  [-77.5, 36.6, -67, 44.9], // Chesapeake to Down East Maine (Canada east of -66.95)
  [-88.1, 41.6, -84.7, 46.1], // Lake Michigan (the only all-US Great Lake)
  // Alaska
  [-168.9, 51, -141, 72], //   Mainland + eastern Aleutians (Yukon east of -141, Russia west of -168.97)
  [-180, 50.5, -168.9, 60], // Bering Sea / central Aleutians
  [172, 50.5, 180, 55], //     Near Islands across the dateline
  [-138, 54.7, -133.5, 58.3], // Southeast panhandle, outer coast (north of Dixon Entrance)
  [-141, 58.3, -137.5, 59.8], // Glacier Bay to Yakutat
  // Islands
  [-161, 18, -154, 23], //     Hawaii
  [-67.95, 17.5, -65, 18.9], //  Puerto Rico, Culebra, Vieques
  [-65.1, 18.2, -64.75, 18.37], // St Thomas / St John (chart tiles go transparent from about 18.38)
  [-65.3, 17.4, -64.42, 18.15], // St Croix (the chart ends at about -64.42)
  [144, 13, 146.5, 21], //     Guam / CNMI
  [-171.2, -14.6, -168, -10.8], // American Samoa (independent Samoa is west of -171.4)
];

/// True when the whole XYZ tile falls inside US ENC coverage (web-mercator
/// tile → lon/lat box, fully-contained test).
bool tileFullyInUSWaters(int z, int x, int y) {
  final n = math.pow(2, z).toDouble();
  final lonW = (x / n) * 360 - 180;
  final lonE = ((x + 1) / n) * 360 - 180;
  double latOfY(int ty) =>
      math.atan(_sinh(math.pi * (1 - (2 * ty) / n))) * 180 / math.pi;
  final latN = latOfY(y);
  final latS = latOfY(y + 1);
  return usEncCoverage.any(
      (b) => lonW >= b[0] && lonE <= b[2] && latS >= b[1] && latN <= b[3]);
}

double _sinh(double v) => (math.exp(v) - math.exp(-v)) / 2;

/// XYZ tile containing a lon/lat at zoom [z] — test/debug helper.
({int x, int y}) tileAt(double lon, double lat, int z) {
  final n = math.pow(2, z).toDouble();
  final x = ((lon + 180) / 360 * n).floor();
  final latRad = lat * math.pi / 180;
  final y =
      ((1 - math.log(math.tan(latRad) + 1 / math.cos(latRad)) / math.pi) /
              2 *
              n)
          .floor();
  return (x: x, y: y);
}
