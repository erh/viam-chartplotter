import Foundation

// Wire types for the Go module's display API (displayapi.go).
// Decoded with .convertFromSnakeCase, so `sog_kn` → `sogKn`, etc.

struct ServerInfo: Decodable {
    let state: Bool
    let depth: Bool
    let route: Bool
    let nav: Bool
    let cameras: [String]
}

struct BoatState: Decodable {
    let lat: Double
    let lng: Double
    let sogKn: Double?
    let headingDeg: Double?
    let cogDeg: Double?
    let depthFt: Double?
    let ts: Double
}

struct TrackPoint: Decodable, Equatable {
    let lat: Double
    let lng: Double
    let ts: Double
}

struct TrackResponse: Decodable {
    let points: [TrackPoint]
}

struct Waypoint: Decodable, Identifiable, Equatable {
    let id: String
    let lat: Double
    let lng: Double
}

struct RouteInfo: Decodable, Equatable {
    let destinationLat: Double?
    let destinationLng: Double?
    let distanceToWaypointM: Double?
    let closingVelocityMS: Double?
    /// Remaining waypoints of the nav service's open goal, in order.
    let waypoints: [Waypoint]?
    /// The nav service's latest goal: "active", "suspended",
    /// "succeeded", "canceled", "failed" (absent with no goal).
    let navState: String?
    /// Saved route the goal was started from; absent for an edited or
    /// ad-hoc route.
    let navRouteName: String?
    /// Distance left along the route (boat to the last waypoint), as
    /// the nav service computes it; present only while the goal is active.
    let navDistanceRemainingM: Double?

    /// The goal is paused: waypoints stay, but nothing advances.
    var navSuspended: Bool { navState == "suspended" }

    var navDistanceRemainingNM: Double? {
        navDistanceRemainingM.map { $0 / 1852.0 }
    }

    var distanceToWaypointNM: Double? {
        distanceToWaypointM.map { $0 / 1852.0 }
    }

    /// Seconds to the active waypoint at the averaged closing velocity
    /// (`history`: the client's closingVelocityMS readings), when the
    /// boat is actually closing and the average has warmed up.
    func etaSeconds(closingHistory history: SpeedAverager) -> Double? {
        guard let d = distanceToWaypointM, closingVelocityMS != nil else { return nil }
        return history.etaMinutes(minSpeed: 0.1) { d / $0 / 60 }.map { $0 * 60 }
    }
}

/// The chartplotter's anchor alarm. The TV only shows it; the anchor is set
/// from the web or phone app.
struct AnchorStatus: Decodable, Equatable {
    let armed: Bool
    let alarm: Bool
    let reason: String
    /// Present only while armed.
    let anchorLatitude: Double?
    let anchorLongitude: Double?
    let radiusM: Double?
    /// Absent until the sensor has had a GPS fix.
    let distanceM: Double?

    static func feet(_ m: Double) -> String { String(format: "%.0f ft", m * 3.28084) }

    var alarmText: String {
        if reason == "no_gps" { return "ANCHOR ALARM: no GPS position" }
        guard let distanceM, let radiusM else { return "ANCHOR ALARM" }
        return "ANCHOR ALARM: \(Self.feet(distanceM)) from the anchor (limit \(Self.feet(radiusM)))"
    }
}

/// Great-circle distance in nautical miles (haversine).
func haversineNM(_ lat1: Double, _ lng1: Double, _ lat2: Double, _ lng2: Double) -> Double {
    let r = 3440.065 // earth radius, nm
    let dLat = (lat2 - lat1) * .pi / 180
    let dLng = (lng2 - lng1) * .pi / 180
    let a =
        sin(dLat / 2) * sin(dLat / 2)
        + cos(lat1 * .pi / 180) * cos(lat2 * .pi / 180) * sin(dLng / 2) * sin(dLng / 2)
    return r * 2 * atan2(sqrt(a), sqrt(1 - a))
}

/// Rolling average of a speed for ETA math — a port of the web's
/// src/lib/speedAverage.ts (keep it and mobile's speed_average.dart in
/// sync). Raw SOG jitters a knot or two tick to tick, so ETAs use the
/// mean of recent samples over a window that grows with the trip:
/// rough ETA < 1 h → 10 s, < 12 h → 30 s, otherwise 60 s ("rough" =
/// the ETA at the 10 s average). Until 10 s of readings have arrived
/// there is no ETA at all — one or two readings are exactly the jitter
/// being hidden. Past that, a longer window uses whatever history it
/// has. Windows are anchored on the newest sample, not the wall clock,
/// so a feed that pauses keeps its last average instead of going blank.
struct SpeedAverager {
    static let warmup: TimeInterval = 10
    static let maxWindow: TimeInterval = 60

    /// Averaging window for an ETA of roughly `roughMinutes`.
    static func window(forEtaMinutes roughMinutes: Double) -> TimeInterval {
        if roughMinutes < 60 { return 10 }
        if roughMinutes < 12 * 60 { return 30 }
        return 60
    }

    private var samples: [(t: Date, v: Double)] = []
    private var first: Date?

    /// Record a reading taken at `t`. Non-finite values are ignored.
    mutating func add(_ speed: Double, at t: Date = Date()) {
        guard speed.isFinite else { return }
        // A clock that steps backwards would leave the window anchored
        // in the future; start over rather than average across the jump.
        if let last = samples.last, t < last.t { clear() }
        if first == nil { first = t }
        samples.append((t, speed))
        let cutoff = t.addingTimeInterval(-Self.maxWindow)
        samples.removeAll { $0.t <= cutoff }
    }

    /// True once readings span the warm-up period.
    var warm: Bool {
        guard let last = samples.last, let first else { return false }
        return last.t.timeIntervalSince(first) >= Self.warmup
    }

    /// Mean of the samples within `window` of the newest, or nil while
    /// still warming up.
    func average(over window: TimeInterval = SpeedAverager.warmup) -> Double? {
        guard warm, let last = samples.last else { return nil }
        let cutoff = last.t.addingTimeInterval(-window)
        let inWindow = samples.filter { $0.t > cutoff }
        guard !inWindow.isEmpty else { return nil }
        return inWindow.reduce(0.0) { $0 + $1.v } / Double(inWindow.count)
    }

    /// ETA in minutes using the scaled window. `minutesAt(speed)` turns a
    /// speed into minutes to go; speeds at or below `minSpeed` mean "not
    /// really moving" and give nil.
    func etaMinutes(minSpeed: Double, _ minutesAt: (Double) -> Double) -> Double? {
        guard let base = average(), base > minSpeed else { return nil }
        let v = average(over: Self.window(forEtaMinutes: minutesAt(base))) ?? base
        return v > minSpeed ? minutesAt(v) : nil
    }

    mutating func clear() {
        samples.removeAll()
        first = nil
    }
}

/// Whether the boat is under way, from SOG readings. Starting takes 10 s at
/// 1 kn or more and stopping a full minute under 0.5 kn, so GPS jitter,
/// swinging at anchor or a pause while docking doesn't flip the screen.
struct MotionDetector {
    /// Nil until the first reading.
    private(set) var isMoving: Bool?
    private var changingSince: Date?

    mutating func add(_ sogKn: Double, at now: Date = Date()) {
        guard let moving = isMoving else {
            isMoving = sogKn >= 1
            return
        }
        guard moving ? sogKn < 0.5 : sogKn >= 1 else {
            changingSince = nil
            return
        }
        let since = changingSince ?? now
        changingSince = since
        if now.timeIntervalSince(since) >= (moving ? 60 : 10) {
            isMoving = !moving
            changingSince = nil
        }
    }
}
