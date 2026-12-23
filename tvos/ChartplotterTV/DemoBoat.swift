import Foundation

/// A made-up boat heading out of New York Harbor, so the app can be seen
/// working without a chartplotter on the network. Everything is a function
/// of the time since `start`: no server, no stored state.
struct DemoBoat {
    /// Stands in for a server address; nothing is ever fetched from it.
    static let url = URL(string: "demo://boat/")!
    static let info = ServerInfo(state: true, depth: true, route: true, nav: true, cameras: [])

    private static let speedKn = 9.0
    /// Where the boat is along the path when the demo starts, so there is
    /// already a track behind it.
    private static let headStartNM = 2.0

    /// Upper Bay, the Narrows, then down the Ambrose approach.
    private static let path: [(lat: Double, lng: Double)] = [
        (40.6780, -74.0330),
        (40.6560, -74.0450),
        (40.6300, -74.0500),
        (40.6060, -74.0450),
        (40.5700, -74.0300),
        (40.5250, -74.0050),
        (40.4900, -73.9400),
    ]

    /// Distance from the first point to each point, nm.
    private static let cumulativeNM: [Double] = {
        var out = [0.0]
        for i in 1..<path.count {
            out.append(
                out[i - 1]
                    + haversineNM(path[i - 1].lat, path[i - 1].lng, path[i].lat, path[i].lng))
        }
        return out
    }()

    private let start = Date()

    /// Distance run along the path; past the end, the trip starts over.
    private func distanceNM(at t: Date) -> Double {
        let total = Self.cumulativeNM.last!
        let run = Self.headStartNM + t.timeIntervalSince(start) / 3600 * Self.speedKn
        return run < total ? run : run.truncatingRemainder(dividingBy: total)
    }

    /// Index of the path point the boat is heading for.
    private static func nextIndex(_ nm: Double) -> Int {
        cumulativeNM.firstIndex { $0 > nm } ?? path.count - 1
    }

    private static func position(_ nm: Double) -> (lat: Double, lng: Double) {
        let i = nextIndex(nm)
        let a = path[i - 1]
        let b = path[i]
        let f = (nm - cumulativeNM[i - 1]) / (cumulativeNM[i] - cumulativeNM[i - 1])
        return (a.lat + (b.lat - a.lat) * f, a.lng + (b.lng - a.lng) * f)
    }

    func state(at t: Date) -> BoatState {
        let nm = distanceNM(at: t)
        let p = Self.position(nm)
        let next = Self.path[Self.nextIndex(nm)]
        let north = next.lat - p.lat
        let east = (next.lng - p.lng) * cos(p.lat * .pi / 180)
        let course = (atan2(east, north) * 180 / .pi + 360).truncatingRemainder(dividingBy: 360)
        // Slow wobbles, so the numbers look alive.
        let s = t.timeIntervalSince(start)
        return BoatState(
            lat: p.lat, lng: p.lng,
            sogKn: Self.speedKn + 0.3 * sin(s / 7),
            headingDeg: (course + 2 * sin(s / 11) + 360).truncatingRemainder(dividingBy: 360),
            cogDeg: course,
            depthFt: 48 + 5 * sin(s / 23),
            ts: t.timeIntervalSince1970)
    }

    func route(at t: Date) -> RouteInfo {
        let nm = distanceNM(at: t)
        let next = Self.nextIndex(nm)
        return RouteInfo(
            destinationLat: nil, destinationLng: nil,
            distanceToWaypointM: nil, closingVelocityMS: nil,
            waypoints: (next..<Self.path.count).map {
                Waypoint(id: "\($0)", lat: Self.path[$0].lat, lng: Self.path[$0].lng)
            },
            navState: "active", navRouteName: "Ambrose",
            navDistanceRemainingM: (Self.cumulativeNM.last! - nm) * 1852)
    }

    func track(at t: Date) -> [TrackPoint] {
        let nm = distanceNM(at: t)
        return stride(from: 0, through: nm, by: 0.05).map { d in
            let p = Self.position(d)
            return TrackPoint(
                lat: p.lat, lng: p.lng,
                ts: t.timeIntervalSince1970 - (nm - d) / Self.speedKn * 3600)
        }
    }
}
