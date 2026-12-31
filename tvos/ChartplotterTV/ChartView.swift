import MapKit
import SwiftUI

/// The hosted checkmate tile server — same merged ENC+OSM raster the
/// web UI uses, served from the fast public host rather than the boat's
/// own renderer. The boat server still provides /api and cameras.
let checkmateTileServer = URL(string: "https://nycmaps.checkmatemaps.com/")!

private let chartZooms = 7...17

/// A tile layer that reports when its first batch of tiles has loaded.
class WatchedTileOverlay: MKTileOverlay {
    /// Called once, shortly after the first batch of tiles has loaded.
    var onFirstLoad: (@MainActor () -> Void)?
    private let lock = NSLock()
    private var pending = 0
    private var loadedAny = false
    private var settled = false

    init(zooms: ClosedRange<Int>) {
        super.init(urlTemplate: nil)
        minimumZ = zooms.lowerBound
        maximumZ = zooms.upperBound
        tileSize = CGSize(width: 256, height: 256)
    }

    override func loadTile(at path: MKTileOverlayPath, result: @escaping (Data?, Error?) -> Void) {
        lock.withLock { pending += 1 }
        super.loadTile(at: path) { [weak self] data, error in
            result(data, error)
            guard let self else { return }
            let first = self.lock.withLock { () -> Bool in
                self.pending -= 1
                if data != nil { self.loadedAny = true }
                guard self.pending == 0, self.loadedAny, !self.settled else { return false }
                self.settled = true
                return true
            }
            if first {
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.5) { self.onFirstLoad?() }
            }
        }
    }
}

/// Checkmate chart tiles. Mirrors the web app's per-zoom style split:
/// `ecdis` for the overview band, `wms` from z12 up. Unlike the web app
/// we don't pass `navaids=0` / `skip=` at high zoom — the TV draws no
/// vector layers, so navaids and structures stay baked into the tiles.
final class ChartTileOverlay: WatchedTileOverlay {
    private let baseURL: URL

    init(baseURL: URL) {
        self.baseURL = baseURL
        super.init(zooms: chartZooms)
    }

    override func url(forTilePath path: MKTileOverlayPath) -> URL {
        let style = path.z >= 12 ? "wms" : "ecdis"
        // Built as a string: appendingPathComponent would percent-encode
        // the query's "?" into the path.
        return URL(string: "noaa-enc/tile/\(path.z)/\(path.x)/\(path.y).png?style=\(style)", relativeTo: baseURL)!
    }
}

/// OpenStreetMap under the chart, as in the web and phone apps: chart tiles
/// are transparent where NOAA has no chart (the BVI, say), and without this
/// Apple's blue map shows through. Tiles the chart is known to cover are not
/// fetched, to go easy on OSM's servers.
final class OSMTileOverlay: WatchedTileOverlay {
    override func url(forTilePath path: MKTileOverlayPath) -> URL {
        URL(string: "https://tile.openstreetmap.org/\(path.z)/\(path.x)/\(path.y).png")!
    }

    override func loadTile(at path: MKTileOverlayPath, result: @escaping (Data?, Error?) -> Void) {
        if tileFullyInUSWaters(z: path.z, x: path.x, y: path.y) {
            result(Self.emptyTile, nil)
            return
        }
        super.loadTile(at: path, result: result)
    }

    private static let emptyTile: Data = {
        let format = UIGraphicsImageRendererFormat()
        format.scale = 1
        format.opaque = false
        return UIGraphicsImageRenderer(size: CGSize(width: 256, height: 256), format: format)
            .pngData { _ in }
    }()
}

final class BoatAnnotation: MKPointAnnotation {}

final class AnchorAnnotation: MKPointAnnotation {}

/// The anchor alarm's circle; red while the alarm is on.
final class AnchorCircle: MKCircle {
    var alarm = false
}

/// Marker class so the renderer can style the own-boat track
/// differently from the magenta route line.
final class TrackPolyline: MKPolyline {}

/// Marker class for the boat nav system's (N2K route sensor) active
/// waypoint line — a separate route from the chartplotter's, drawn in
/// the web app's solid green so the two never read as one.
final class N2KPolyline: MKPolyline {}

/// The TV hangs on a wall across the room, so sit two zoom levels
/// further out than the web app does at every speed.
let tvZoomOffset: Double = 2

/// Web app's speed-adjusted zoom (marineMap.svelte): zoom 16 stopped,
/// backing out as speed rises — minus the TV offset, clamped to the
/// chart's useful band.
func autoZoomLevel(sogKn: Double?, offset: Double = tvZoomOffset) -> Double {
    let s = max(0, (sogKn ?? 0).rounded(.down))
    var z = (16 - pow(s, 0.41)).rounded(.down) - offset
    if z <= 0 { z = 1 }
    return min(max(z, 8), 16 - offset)
}

/// The live chart. Measures its space first: the map's own bounds are still
/// zero when it is first given a region, and guessing full screen left a
/// smaller map zoomed out several times too far.
struct ChartMapView: View {
    let state: BoatState?
    let route: RouteInfo?
    let track: [TrackPoint]
    let anchor: AnchorStatus?
    var zoomOffset = tvZoomOffset
    var allowsZoom = true
    /// Off for a map that is only a picture: it then never takes focus.
    var isInteractive = true
    @Binding var isPanning: Bool

    var body: some View {
        GeometryReader { geo in
            if geo.size.width > 0, geo.size.height > 0 {
                ChartMapRepresentable(
                    size: geo.size, state: state, route: route, track: track,
                    anchor: anchor, zoomOffset: zoomOffset, allowsZoom: allowsZoom,
                    isInteractive: isInteractive, isPanning: $isPanning)
            }
        }
    }
}

private struct ChartMapRepresentable: UIViewRepresentable {
    let size: CGSize
    let state: BoatState?
    let route: RouteInfo?
    let track: [TrackPoint]
    let anchor: AnchorStatus?
    let zoomOffset: Double
    let allowsZoom: Bool
    let isInteractive: Bool
    /// Set true (by the map, via pan detection) when the user has taken
    /// the camera; while true auto-follow/zoom leave the map alone. The
    /// chart screen clears it from its "stop panning" button.
    @Binding var isPanning: Bool

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeUIView(context: Context) -> MKMapView {
        let map = MKMapView()
        map.delegate = context.coordinator
        map.pointOfInterestFilter = .excludingAll
        // Off removes MapKit's zoom slider, which sits behind the route
        // panel, along with zooming by hand.
        map.isZoomEnabled = allowsZoom
        map.isUserInteractionEnabled = isInteractive
        // Never let the camera back out below the chart's z7/z8 band —
        // an overview render server-side is ~10s of wasted work for a
        // scale we don't show.
        map.cameraZoomRange = MKMapView.CameraZoomRange(
            minCenterCoordinateDistance: 500,
            maxCenterCoordinateDistance: 4_000_000)
        return map
    }

    func updateUIView(_ map: MKMapView, context: Context) {
        let co = context.coordinator
        co.onUserPan = {
            Task { @MainActor in isPanning = true }
        }
        updateAnchor(map, co: co)
        guard let state else { return }
        let center = CLLocationCoordinate2D(latitude: state.lat, longitude: state.lng)

        // Boat marker, rotated to heading (map stays north-up).
        if co.boat == nil {
            let b = BoatAnnotation()
            co.boat = b
            map.addAnnotation(b)
        }
        co.boat?.coordinate = center
        co.heading = state.headingDeg ?? state.cogDeg ?? 0
        if let view = co.boat.flatMap(map.view(for:)) {
            view.transform = CGAffineTransform(rotationAngle: co.heading * .pi / 180)
        }

        // Auto-follow + speed zoom. Every camera move makes MapKit
        // redraw the overlay canvas, which flashes the underlying Apple
        // map (blue ocean) through the chart — so touch the camera as
        // rarely as possible: setRegion when the zoom band changes, and
        // a recenter only once the boat leaves the middle of the view.
        // Between recenters the boat annotation crawls across a stable
        // chart, which is what a wall display should do anyway.
        //
        // The zoom band itself needs damping: raw SOG jitters a couple
        // of knots tick to tick, and the formula floors the speed, so an
        // undamped zoom flips between adjacent levels every poll — the
        // map strobes. Smooth the SOG and require the new band to hold
        // for a stretch before honoring it.
        //
        // While the user is panning, the camera is theirs — annotations
        // and overlays keep updating, but follow/zoom stand down until
        // the "stop panning" button clears the flag, then snap back.
        if co.size != size {
            // Refit to the new space, like a first fix.
            co.size = size
            co.lastZoom = -1
        }
        if co.zoomOffset != zoomOffset {
            // Zoomed by hand: straight away, without the damping meant for
            // speed changes.
            co.zoomOffset = zoomOffset
            co.lastZoom = -1
        }
        if isPanning {
            co.wasPanning = true
        } else {
            if co.wasPanning {
                co.wasPanning = false
                co.lastZoom = -1
            }
            let sog = state.sogKn ?? 0
            co.smoothedSog = co.smoothedSog < 0 ? sog : co.smoothedSog * 0.9 + sog * 0.1
            let zoom = autoZoomLevel(sogKn: co.smoothedSog, offset: zoomOffset)
            if co.lastZoom < 0 {
                // First fix (or just resumed from panning): jump there.
                co.lastZoom = zoom
                co.programmaticMove(map)
                map.setRegion(region(center: center, zoom: zoom, size: size), animated: false)
                // On some launches (about 1 in 5) MapKit loads the chart's
                // tiles but doesn't draw them until the camera next moves.
                // We don't know why, so move it slightly once they are in.
                if !co.chartAdded {
                    co.chartAdded = true
                    let chart = ChartTileOverlay(baseURL: checkmateTileServer)
                    let osm = OSMTileOverlay(zooms: chartZooms)
                    let nudge: @MainActor () -> Void = { [weak map, weak co] in
                        guard let map, let co, !co.wasPanning else { return }
                        var c = map.centerCoordinate
                        c.latitude += map.region.span.latitudeDelta * 0.01
                        co.programmaticMove(map)
                        map.setCenter(c, animated: true)
                    }
                    chart.onFirstLoad = nudge
                    osm.onFirstLoad = nudge
                    map.insertOverlay(chart, at: 0, level: .aboveLabels)
                    map.insertOverlay(osm, at: 0, level: .aboveLabels)
                }
            } else if zoom != co.lastZoom {
                if zoom == co.pendingZoom {
                    co.pendingZoomTicks += 1
                } else {
                    co.pendingZoom = zoom
                    co.pendingZoomTicks = 1
                }
                if co.pendingZoomTicks >= 15 {
                    co.lastZoom = zoom
                    co.pendingZoomTicks = 0
                    co.programmaticMove(map)
                    map.setRegion(region(center: center, zoom: zoom, size: size), animated: true)
                }
            } else {
                co.pendingZoomTicks = 0
                let span = map.region.span
                let dLat = abs(center.latitude - map.centerCoordinate.latitude)
                let dLng = abs(center.longitude - map.centerCoordinate.longitude)
                if dLat > span.latitudeDelta * 0.2 || dLng > span.longitudeDelta * 0.2 {
                    co.programmaticMove(map)
                    map.setCenter(center, animated: true)
                }
            }
        }

        updateRouteOverlay(map, co: co, boat: center)
        updateN2KOverlay(map, co: co, boat: center)
        updateTrackOverlay(map, co: co)
    }

    /// The dropped anchor and its alarm circle. Rebuilt only when the anchor,
    /// radius or alarm changed — same flash-avoidance rule as the lines.
    private func updateAnchor(_ map: MKMapView, co: Coordinator) {
        guard let anchor, anchor.armed, let lat = anchor.anchorLatitude,
            let lng = anchor.anchorLongitude, let radius = anchor.radiusM
        else {
            if let old = co.anchorCircle { map.removeOverlay(old) }
            if let old = co.anchorMark { map.removeAnnotation(old) }
            co.anchorCircle = nil
            co.anchorMark = nil
            return
        }
        let center = CLLocationCoordinate2D(latitude: lat, longitude: lng)
        let mark = co.anchorMark ?? AnchorAnnotation()
        if mark.coordinate.latitude != lat || mark.coordinate.longitude != lng {
            mark.coordinate = center
        }
        if co.anchorMark == nil {
            co.anchorMark = mark
            map.addAnnotation(mark)
        }
        if let old = co.anchorCircle, old.radius == radius, old.alarm == anchor.alarm,
            co.anchorCircleKey == "\(lat),\(lng)"
        {
            return
        }
        let circle = AnchorCircle(center: center, radius: radius)
        circle.alarm = anchor.alarm
        let old = co.anchorCircle
        co.anchorCircle = circle
        co.anchorCircleKey = "\(lat),\(lng)"
        map.addOverlay(circle, level: .aboveLabels)
        if let old { map.removeOverlay(old) }
    }

    /// Own-boat track from /api/track. The server samples every 10s and
    /// the client refetches every 30s, so rebuild only when the data
    /// actually grew — same flash-avoidance rule as the route line.
    private func updateTrackOverlay(_ map: MKMapView, co: Coordinator) {
        guard track.count >= 2 else { return }
        let lastTs = track.last?.ts ?? 0
        if track.count == co.lastTrackCount, lastTs == co.lastTrackTs, co.trackLine != nil {
            return
        }
        co.lastTrackCount = track.count
        co.lastTrackTs = lastTs
        let coords = track.map { CLLocationCoordinate2D(latitude: $0.lat, longitude: $0.lng) }
        let line = TrackPolyline(coordinates: coords, count: coords.count)
        let old = co.trackLine
        co.trackLine = line
        map.addOverlay(line, level: .aboveLabels)
        if let old {
            map.removeOverlay(old)
        }
    }

    /// Convert a web-map tile zoom to a coordinate region for this view
    /// size: resolution (m/px) at zoom z is 156543·cos(lat)/2^z.
    private func region(center: CLLocationCoordinate2D, zoom: Double, size: CGSize) -> MKCoordinateRegion {
        let latRad = center.latitude * .pi / 180
        let metersPerPx = 156543.03392 * cos(latRad) / pow(2, zoom)
        let latDelta = Double(size.height) * metersPerPx / 111_320
        let lngDelta = Double(size.width) * metersPerPx / (111_320 * cos(latRad))
        return MKCoordinateRegion(
            center: center,
            span: MKCoordinateSpan(latitudeDelta: latDelta, longitudeDelta: lngDelta))
    }

    /// Magenta route line: boat → the chartplotter nav service's
    /// waypoints, in order. Same geometry the web app's nav-route layer
    /// draws, and the one the route panel's Next/Final are measured on.
    ///
    /// Replacing an overlay makes MapKit redraw its whole overlay
    /// canvas, which reads as a flash — so rebuild only when the route
    /// itself changed or the boat has moved enough (~200 m, a few px at
    /// these zooms) to visibly kink the first leg, not per poll tick.
    private func updateRouteOverlay(_ map: MKMapView, co: Coordinator, boat: CLLocationCoordinate2D) {
        let targets = (route?.waypoints ?? []).map {
            CLLocationCoordinate2D(latitude: $0.lat, longitude: $0.lng)
        }
        co.routeLine = replaceLine(
            map, old: co.routeLine, boat: boat, targets: targets,
            lastKey: &co.lastRouteKey, lastBoat: &co.lastRouteBoat,
            make: { MKPolyline(coordinates: $0, count: $0.count) })
    }

    /// Green line: boat → the boat nav system's own active waypoint (the
    /// N2K route sensor's destination). Independent of the nav-service
    /// route above — the MFD may be steering to something else entirely,
    /// so it gets its own line, own colour, own panel block.
    private func updateN2KOverlay(_ map: MKMapView, co: Coordinator, boat: CLLocationCoordinate2D) {
        var targets: [CLLocationCoordinate2D] = []
        if let dLat = route?.destinationLat, let dLng = route?.destinationLng {
            targets = [CLLocationCoordinate2D(latitude: dLat, longitude: dLng)]
        }
        co.n2kLine = replaceLine(
            map, old: co.n2kLine, boat: boat, targets: targets,
            lastKey: &co.lastN2KKey, lastBoat: &co.lastN2KBoat,
            make: { N2KPolyline(coordinates: $0, count: $0.count) })
    }

    /// Shared rebuild rule for the boat-anchored lines: returns the
    /// overlay now on the map (the old one when nothing changed enough,
    /// nil when there are no targets).
    private func replaceLine<L: MKPolyline>(
        _ map: MKMapView, old: L?, boat: CLLocationCoordinate2D,
        targets: [CLLocationCoordinate2D],
        lastKey: inout String, lastBoat: inout CLLocationCoordinate2D,
        make: ([CLLocationCoordinate2D]) -> L
    ) -> L? {
        if targets.isEmpty {
            if let old { map.removeOverlay(old) }
            lastKey = ""
            return nil
        }
        let key = targets.map { String(format: "%.5f,%.5f", $0.latitude, $0.longitude) }
            .joined(separator: ";")
        let boatMoved = MKMapPoint(boat).distance(to: MKMapPoint(lastBoat)) > 200
        if key == lastKey, !boatMoved, let old {
            return old
        }
        lastKey = key
        lastBoat = boat
        let line = make([boat] + targets)
        map.addOverlay(line, level: .aboveLabels)
        if let old { map.removeOverlay(old) }
        return line
    }

    final class Coordinator: NSObject, MKMapViewDelegate {
        var boat: BoatAnnotation?
        var routeLine: MKPolyline?
        var anchorMark: AnchorAnnotation?
        var anchorCircle: AnchorCircle?
        var anchorCircleKey = ""
        var heading: Double = 0
        var size = CGSize.zero
        var zoomOffset: Double?
        var lastZoom: Double = -1
        var chartAdded = false
        var smoothedSog: Double = -1
        var pendingZoom: Double = -1
        var pendingZoomTicks = 0
        var lastRouteKey = ""
        var lastRouteBoat = CLLocationCoordinate2D(latitude: 0, longitude: 0)
        var n2kLine: N2KPolyline?
        var lastN2KKey = ""
        var lastN2KBoat = CLLocationCoordinate2D(latitude: 0, longitude: 0)
        var trackLine: TrackPolyline?
        var lastTrackCount = 0
        var lastTrackTs: Double = 0

        // Pan detection: camera moves we made are counted before they
        // start, so a region change with no pending count — that lands
        // meaningfully away from where we last put the camera — is the
        // user panning. Layout/first-load region changes don't qualify.
        var onUserPan: (() -> Void)?
        var wasPanning = false
        var pendingProgrammaticMoves = 0
        var lastSetCenter: CLLocationCoordinate2D?

        private var lastMove = 0

        func programmaticMove(_ map: MKMapView) {
            pendingProgrammaticMoves += 1
            lastMove += 1
            // MapKit doesn't report every move, and one left pending would
            // hide the user's next pan. All of ours are over within a second.
            let move = lastMove
            DispatchQueue.main.asyncAfter(deadline: .now() + 1) { [weak self, weak map] in
                guard let self, let map, self.lastMove == move,
                    self.pendingProgrammaticMoves > 0
                else { return }
                self.pendingProgrammaticMoves = 0
                self.lastSetCenter = map.centerCoordinate
            }
        }

        func mapView(_ mapView: MKMapView, regionDidChangeAnimated animated: Bool) {
            if pendingProgrammaticMoves > 0 {
                pendingProgrammaticMoves -= 1
                lastSetCenter = mapView.centerCoordinate
                return
            }
            guard lastZoom >= 0, let expected = lastSetCenter else { return }
            // One press sideways moves the map about 3% of its width.
            let span = mapView.region.span
            let dLat = abs(mapView.centerCoordinate.latitude - expected.latitude)
            let dLng = abs(mapView.centerCoordinate.longitude - expected.longitude)
            if dLat > span.latitudeDelta * 0.02 || dLng > span.longitudeDelta * 0.02 {
                lastSetCenter = mapView.centerCoordinate
                onUserPan?()
            }
        }

        func mapView(_ mapView: MKMapView, rendererFor overlay: MKOverlay) -> MKOverlayRenderer {
            if let tiles = overlay as? MKTileOverlay {
                return MKTileOverlayRenderer(tileOverlay: tiles)
            }
            if let circle = overlay as? AnchorCircle {
                let r = MKCircleRenderer(circle: circle)
                let color: UIColor = circle.alarm ? .systemRed : .systemYellow
                r.strokeColor = color
                r.fillColor = color.withAlphaComponent(0.15)
                r.lineWidth = 4
                return r
            }
            if let line = overlay as? TrackPolyline {
                let r = MKPolylineRenderer(polyline: line)
                r.strokeColor = UIColor.systemBlue.withAlphaComponent(0.7)
                r.lineWidth = 3
                return r
            }
            if let line = overlay as? N2KPolyline {
                // Web app's style for the same line: solid green, 3px.
                let r = MKPolylineRenderer(polyline: line)
                r.strokeColor = UIColor.systemGreen.withAlphaComponent(0.9)
                r.lineWidth = 3
                return r
            }
            if let line = overlay as? MKPolyline {
                let r = MKPolylineRenderer(polyline: line)
                r.strokeColor = UIColor.magenta.withAlphaComponent(0.8)
                r.lineWidth = 4
                r.lineDashPattern = [10, 8]
                return r
            }
            return MKOverlayRenderer(overlay: overlay)
        }

        func mapView(_ mapView: MKMapView, viewFor annotation: MKAnnotation) -> MKAnnotationView? {
            if annotation is AnchorAnnotation {
                let id = "anchor"
                let view =
                    mapView.dequeueReusableAnnotationView(withIdentifier: id)
                    ?? MKAnnotationView(annotation: annotation, reuseIdentifier: id)
                view.annotation = annotation
                view.image = Self.anchorImage
                return view
            }
            guard annotation is BoatAnnotation else { return nil }
            let id = "boat"
            let view =
                mapView.dequeueReusableAnnotationView(withIdentifier: id)
                ?? MKAnnotationView(annotation: annotation, reuseIdentifier: id)
            view.annotation = annotation
            view.image = Self.boatImage
            view.transform = CGAffineTransform(rotationAngle: heading * .pi / 180)
            return view
        }

        /// SF Symbols has no anchor, so draw the text glyph.
        static let anchorImage: UIImage = {
            let text = NSAttributedString(
                string: "⚓\u{FE0E}",
                attributes: [
                    .font: UIFont.systemFont(ofSize: 40, weight: .bold),
                    .foregroundColor: UIColor.systemYellow,
                    .strokeColor: UIColor.black,
                    .strokeWidth: -4,
                ])
            return UIGraphicsImageRenderer(size: text.size()).image { _ in
                text.draw(at: .zero)
            }
        }()

        /// A simple bow-up arrow: red fill, white outline, drawn once.
        static let boatImage: UIImage = {
            let size = CGSize(width: 44, height: 44)
            return UIGraphicsImageRenderer(size: size).image { ctx in
                let p = UIBezierPath()
                p.move(to: CGPoint(x: 22, y: 4))       // bow
                p.addLine(to: CGPoint(x: 34, y: 40))   // starboard quarter
                p.addLine(to: CGPoint(x: 22, y: 32))   // stern notch
                p.addLine(to: CGPoint(x: 10, y: 40))   // port quarter
                p.close()
                UIColor.systemRed.setFill()
                UIColor.white.setStroke()
                p.lineWidth = 2.5
                p.fill()
                p.stroke()
            }
        }()
    }
}
