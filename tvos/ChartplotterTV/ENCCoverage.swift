import Foundation

/// Where the NOAA chart is known to cover a tile, so the OpenStreetMap tile
/// under it can be skipped. Ported from the web app (src/lib/encCoverage.ts,
/// which explains the boxes) and also in mobile/lib/map/us_enc_coverage.dart
/// — keep in sync.
///
/// (lonW, latS, lonE, latN)
private let usENCCoverage: [(Double, Double, Double, Double)] = [
    (-126, 32.6, -117, 48.2),  // West coast, Mexico border to Juan de Fuca
    (-123, 47, -122, 48.95),  // Puget Sound (east of the Canadian Gulf Islands)
    (-97.6, 26, -79.5, 30.8),  // Gulf coast + north/central Florida (Rio Grande up)
    (-83.2, 24.3, -80.1, 26),  // South Florida + Keys (clear of Cuba and Bahamas)
    (-81.6, 30.8, -75, 36.6),  // Southeast Atlantic, Georgia to Cape Hatteras
    (-77.5, 36.6, -67, 44.9),  // Chesapeake to Down East Maine (Canada east of -66.95)
    (-88.1, 41.6, -84.7, 46.1),  // Lake Michigan (the only all-US Great Lake)
    (-168.9, 51, -141, 72),  // Mainland + eastern Aleutians (Yukon east of -141, Russia west of -168.97)
    (-180, 50.5, -168.9, 60),  // Bering Sea / central Aleutians
    (172, 50.5, 180, 55),  // Near Islands across the dateline
    (-138, 54.7, -133.5, 58.3),  // Southeast panhandle, outer coast (north of Dixon Entrance)
    (-141, 58.3, -137.5, 59.8),  // Glacier Bay to Yakutat
    (-161, 18, -154, 23),  // Hawaii
    (-67.95, 17.5, -65, 18.9),  // Puerto Rico, Culebra, Vieques
    (-65.1, 18.2, -64.75, 18.37),  // St Thomas / St John (chart tiles go transparent from about 18.38)
    (-65.3, 17.4, -64.42, 18.15),  // St Croix (the chart ends at about -64.42)
    (144, 13, 146.5, 21),  // Guam / CNMI
    (-171.2, -14.6, -168, -10.8),  // American Samoa (independent Samoa is west of -171.4)
]

/// True when the whole XYZ tile falls inside US ENC coverage.
func tileFullyInUSWaters(z: Int, x: Int, y: Int) -> Bool {
    let n = pow(2, Double(z))
    let lonW = Double(x) / n * 360 - 180
    let lonE = Double(x + 1) / n * 360 - 180
    let latN = atan(sinh(.pi * (1 - 2 * Double(y) / n))) * 180 / .pi
    let latS = atan(sinh(.pi * (1 - 2 * Double(y + 1) / n))) * 180 / .pi
    return usENCCoverage.contains { b in
        lonW >= b.0 && lonE <= b.2 && latS >= b.1 && latN <= b.3
    }
}
