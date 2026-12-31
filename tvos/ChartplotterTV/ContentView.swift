import SwiftUI

struct ContentView: View {
    @EnvironmentObject var client: ChartplotterClient

    var body: some View {
        if client.baseURL != nil {
            ChartScreen()
        } else {
            DiscoveryView()
        }
    }
}

/// Connect flow: Bonjour list of every chartplotter on the network, with
/// manual host:port entry as the fallback. Reconnects to the remembered
/// boat as soon as it's seen online; with nothing remembered and exactly
/// one boat around, connects on its own after a short grace period.
struct DiscoveryView: View {
    @EnvironmentObject var client: ChartplotterClient
    @StateObject private var discovery = ServerDiscovery()
    @State private var manualHost = ""
    @State private var connecting = false
    @State private var autoConnectTask: Task<Void, Never>?
    @State private var probedSavedURL = false
    @State private var manualError: String?

    var body: some View {
        VStack(spacing: 32) {
            Text("Checkmate Chart Plotter")
                .font(.largeTitle.bold())
            if connecting {
                ProgressView("Connecting…")
            } else if discovery.servers.isEmpty {
                ProgressView("Looking for the boat on this network…")
            } else {
                VStack(spacing: 16) {
                    ForEach(discovery.servers) { server in
                        Button { connect(server) } label: {
                            HStack(spacing: 12) {
                                Text(server.name)
                                if server.name == client.savedServerName {
                                    Text("last used")
                                        .font(.caption)
                                        .foregroundStyle(.secondary)
                                }
                            }
                        }
                    }
                }
                if let saved = client.savedServerName,
                    !discovery.servers.contains(where: { $0.name == saved })
                {
                    Text("“\(saved)” is offline — it connects automatically when it appears, or pick a boat above.")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            }
            HStack(spacing: 16) {
                TextField("boat address (e.g. cm90-main1 or 10.1.2.3:8888)", text: $manualHost)
                    .frame(maxWidth: 700)
                Button("Connect") { connectManual(manualHost) }
                    .disabled(manualHost.isEmpty || connecting)
            }
            .padding(.top, 24)
            if !client.recentAddresses.isEmpty {
                HStack(spacing: 16) {
                    Text("Recent")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    ForEach(client.recentAddresses, id: \.self) { address in
                        Button(address) { connectManual(address) }
                            .disabled(connecting)
                    }
                }
            }
            if let manualError {
                Text(manualError)
                    .font(.callout)
                    .foregroundStyle(.orange)
            }
            Button("Try the demo boat") { client.connectDemo() }
                .disabled(connecting)
            Text("Not a substitute for official charts. Privacy policy: erh.github.io/viam-chartplotter/privacy.html")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
        .padding(60)
        .onAppear {
            discovery.start()
            probeSavedURL()
        }
        .onDisappear {
            discovery.stop()
            autoConnectTask?.cancel()
        }
        .onChange(of: discovery.servers) { _, servers in
            autoConnect(servers)
        }
    }

    /// Zero-config rules, in priority order:
    /// 1. The remembered boat is online → connect to it, even with others
    ///    around (that's the whole point of remembering).
    /// 2. Nothing remembered and exactly one boat stays alone for a couple
    ///    of seconds → connect (the grace period lets a second boat show
    ///    up and turn this into a choice instead).
    /// A remembered boat that stays offline never silently falls through
    /// to a different one — switching boats is the user's call.
    private func autoConnect(_ servers: [DiscoveredServer]) {
        guard !connecting, client.baseURL == nil, !client.userIsChoosing else { return }
        autoConnectTask?.cancel()
        if let saved = client.savedServerName {
            if let match = servers.first(where: { $0.name == saved }) {
                connect(match)
            }
            return
        }
        guard client.savedURL == nil, servers.count == 1 else { return }
        let candidate = servers[0]
        autoConnectTask = Task {
            try? await Task.sleep(nanoseconds: 2_000_000_000)
            guard !Task.isCancelled, !connecting, client.baseURL == nil,
                discovery.servers.map(\.name) == [candidate.name]
            else { return }
            connect(candidate)
        }
    }

    /// A remembered manual URL has no Bonjour name to watch for; probe it
    /// once and reconnect only when a chartplotter actually answers there.
    private func probeSavedURL() {
        guard client.savedServerName == nil, let url = client.savedURL, !probedSavedURL else {
            return
        }
        probedSavedURL = true
        connecting = true
        Task {
            if let found = await ChartplotterClient.findServer(at: url) {
                client.connect(to: found)
            }
            connecting = false
        }
    }

    private func connect(_ server: DiscoveredServer) {
        connecting = true
        autoConnectTask?.cancel()
        Task {
            if let url = await discovery.resolveURL(for: server) {
                client.connect(to: url, rememberName: server.name)
            }
            connecting = false
        }
    }

    /// Only connects once a chartplotter answers, so a wrong port or a typo
    /// says so here instead of on an empty chart screen.
    private func connectManual(_ address: String) {
        var s = address.trimmingCharacters(in: .whitespaces)
        if !s.contains("://") { s = "http://" + s }
        guard let url = URL(string: s), url.host() != nil else {
            manualError = "“\(address)” isn't a valid address."
            return
        }
        manualError = nil
        connecting = true
        autoConnectTask?.cancel()
        Task {
            if let found = await ChartplotterClient.findServer(at: url) {
                client.connect(to: found)
            } else {
                manualError = "No chartplotter answered at \(address)."
            }
            connecting = false
        }
    }
}

/// Display brightness for a salon TV: full day, dimmed dusk, and a
/// heavily-dimmed red-tinted night palette.
enum DisplayMode: String, CaseIterable {
    case day, dusk, night

    var next: DisplayMode {
        let all = Self.allCases
        return all[(all.firstIndex(of: self)! + 1) % all.count]
    }

    var icon: String {
        switch self {
        case .day: return "sun.max.fill"
        case .dusk: return "sun.horizon.fill"
        case .night: return "moon.fill"
        }
    }
}

struct ChartScreen: View {
    @EnvironmentObject var client: ChartplotterClient

    @State private var fullScreenCamera: CameraID?
    @State private var isPanning = false
    @State private var lastPan: Date?
    /// Cameras-big mode: cameras fill the screen, the chart shrinks to
    /// a corner inset. Follows the boat's motion (see wantsCameras);
    /// Play/Pause toggles it and Menu exits, until the motion changes or
    /// the chart has been left up a while on a stopped boat.
    @State private var camerasBig = false
    /// The last automatic choice, so each change of motion is applied once
    /// and doesn't fight a choice made with the remote.
    @State private var autoCameras: Bool?
    /// Options dialog, opened with Menu when nothing else is active.
    /// The chart map swallows every directional press for panning, so
    /// the floating buttons are unreachable by focus once the map has
    /// it — the dialog's buttons are how those actions are reached from
    /// the remote (and the simulator's arrow keys).
    @State private var showOptions = false
    @AppStorage("displayMode") private var displayModeRaw = DisplayMode.day.rawValue

    private var displayMode: DisplayMode {
        DisplayMode(rawValue: displayModeRaw) ?? .day
    }

    /// Levels closer (or wider, below zero) than the automatic zoom, set
    /// with the remote in zoom mode. The full-screen chart only.
    @State private var zoomAdjust: Double = 0
    @State private var isZooming = false
    /// Zoom was picked in the options dialog, which has to close first.
    @State private var zoomNext = false

    /// The demo sits closer in, so the harbor fills the screen.
    private var mapZoomOffset: Double { client.isDemo ? 0 : tvZoomOffset }

    /// The layout the boat's motion calls for: cameras when stationary, the
    /// chart with camera thumbnails under way. Nil while there is nothing to
    /// go on, or no cameras.
    private var wantsCameras: Bool? {
        guard let moving = client.motion.isMoving, !(client.info?.cameras ?? []).isEmpty
        else { return nil }
        return !moving
    }

    /// Follow a change of motion, unless someone is panning the chart; then
    /// it waits until they stop.
    private func applyMotionLayout() {
        guard !isPanning, !isZooming, let wants = wantsCameras, wants != autoCameras
        else { return }
        autoCameras = wants
        camerasBig = wants
    }

    /// A chart opened or panned by hand on a stopped boat goes back to the
    /// cameras after this long untouched.
    private static let chartTimeout: Duration = .seconds(300)

    private struct ChartVisit: Equatable {
        let onStoppedBoat: Bool
        let lastPan: Date?
        let isPanning: Bool
        let isZooming: Bool
        let zoomAdjust: Double
    }

    private var chartVisit: ChartVisit {
        ChartVisit(
            onStoppedBoat: wantsCameras == true && !camerasBig,
            lastPan: lastPan, isPanning: isPanning,
            isZooming: isZooming, zoomAdjust: zoomAdjust)
    }

    /// Closest is one level past the web app's when stopped, which is as far
    /// as the tiles go; widest is five out from the automatic zoom.
    private func zoom(by step: Double) {
        zoomAdjust = min(max(zoomAdjust + step, -5), mapZoomOffset + 1)
    }

    /// Up and down zoom, a press finishes. Presented over the chart rather
    /// than drawn on it: the map holds on to focus, and would get the
    /// presses instead.
    private var zoomPanel: some View {
        Button { isZooming = false } label: {
            VStack(spacing: 4) {
                Label("Zoom", systemImage: "plus.magnifyingglass")
                    .font(.body.bold())
                Text("up: closer, down: wider, press: done")
                    .font(.caption)
            }
            .panelStyle()
        }
        .buttonStyle(.card)
        .onMoveCommand { direction in
            switch direction {
            case .up: zoom(by: 1)
            case .down: zoom(by: -1)
            default: break
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottom)
        .padding(24)
        .onPlayPauseCommand { isZooming = false }
        .onExitCommand { isZooming = false }
        .presentationBackground(.clear)
    }

    private var chartHasOwnCell: Bool {
        CameraGridView<EmptyView>.hasSpareCell(cameras: client.info?.cameras.count ?? 0)
    }

    /// The chart beside the cameras: one level closer than full screen,
    /// since it has far less room around the boat.
    private var sideChart: some View {
        ChartMapView(
            state: client.state, route: client.route,
            track: client.track, anchor: client.anchor,
            zoomOffset: max(0, mapZoomOffset - 1),
            allowsZoom: false, isInteractive: false, isPanning: .constant(false)
        )
    }

    var body: some View {
        ZStack(alignment: .topLeading) {
            if camerasBig {
                CameraGridView(
                    fullScreen: $fullScreenCamera, showChart: { camerasBig = false }
                ) { sideChart }
                .ignoresSafeArea()
            } else {
                ChartMapView(
                    state: client.state, route: client.route,
                    track: client.track, anchor: client.anchor,
                    zoomOffset: mapZoomOffset - zoomAdjust,
                    allowsZoom: !client.isDemo,
                    isPanning: Binding(
                        get: { isPanning },
                        set: {
                            isPanning = $0
                            lastPan = Date()
                        })
                )
                .ignoresSafeArea()
            }
            // Night dimming sits over the chart + cameras but under the
            // panels/buttons so controls stay readable. Plain alpha
            // overlays — blend modes over UIKit-backed views are
            // unreliable on tvOS.
            if displayMode != .day {
                Color.black.opacity(displayMode == .night ? 0.6 : 0.4)
                    .ignoresSafeArea()
                    .allowsHitTesting(false)
                if displayMode == .night {
                    Color.red.opacity(0.15)
                        .ignoresSafeArea()
                        .allowsHitTesting(false)
                }
            }
            // Basic data: one tight strip along the top.
            dataBar
                .opacity(client.isOffline ? 0.5 : 1)
                .padding(24)
            // Route data: compact block on the right edge (chart mode
            // only — cameras-big gives the pixels to the cameras).
            if !camerasBig {
                VStack {
                    routePanel
                    Spacer()
                }
                .frame(maxWidth: .infinity, alignment: .trailing)
                .padding(24)
                .opacity(client.isOffline ? 0.5 : 1)
            }
            // Cameras-big with no spare cell: chart inset, bottom-right.
            if camerasBig, !chartHasOwnCell {
                VStack {
                    Spacer()
                    HStack {
                        Spacer()
                        sideChart
                        .frame(width: 720, height: 405)
                        .clipShape(RoundedRectangle(cornerRadius: 14))
                        .overlay(
                            RoundedRectangle(cornerRadius: 14)
                                .stroke(.white.opacity(0.7), lineWidth: 2)
                        )
                    }
                }
                .padding(24)
            }
            if !camerasBig, !isZooming {
            VStack {
                Spacer()
                HStack(alignment: .bottom) {
                    CameraRow(fullScreen: $fullScreenCamera)
                    Spacer()
                    if isPanning {
                        VStack(spacing: 4) {
                            Label("Stop Panning", systemImage: "location.fill")
                                .font(.body.bold())
                            Text("press Play/Pause or Menu")
                                .font(.caption)
                                .foregroundStyle(.white.opacity(0.75))
                        }
                        .padding(.horizontal, 20)
                        .padding(.vertical, 12)
                        .background(.blue.opacity(0.85), in: RoundedRectangle(cornerRadius: 16))
                        .foregroundStyle(.white)
                    }
                    // Back to the boat chooser (e.g. several chartplotters
                    // on the network, or a mistyped manual address).
                    Button {
                        client.switchServer()
                    } label: {
                        Image(systemName: "antenna.radiowaves.left.and.right")
                            .font(.title3)
                            .padding(14)
                            .background(.black.opacity(0.55), in: Circle())
                            .foregroundStyle(.white)
                    }
                    .buttonStyle(.card)
                    Button {
                        displayModeRaw = displayMode.next.rawValue
                    } label: {
                        Image(systemName: displayMode.icon)
                            .font(.title3)
                            .padding(14)
                            .background(.black.opacity(0.55), in: Circle())
                            .foregroundStyle(.white)
                    }
                    .buttonStyle(.card)
                }
            }
            .padding(24)
            }
            // OpenStreetMap requires its credit on the map itself. Below the
            // buttons, in the margin outside the safe area, but clear of the
            // edge that many TVs crop.
            Text("NOAA, © OpenStreetMap contributors")
                .font(.system(size: 12))
                .foregroundStyle(.white)
                .padding(.horizontal, 6)
                .padding(.vertical, 2)
                .background(.black.opacity(0.5), in: Capsule())
                .padding(.trailing, 60)
                .padding(.bottom, 36)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .bottomTrailing)
                .ignoresSafeArea()
                .allowsHitTesting(false)
            // Above everything, in both layouts and every display mode.
            if let anchor = client.anchor, anchor.alarm {
                Text(anchor.alarmText)
                    .font(.title2.bold())
                    .padding(.horizontal, 32)
                    .padding(.vertical, 18)
                    .background(.red, in: RoundedRectangle(cornerRadius: 14))
                    .foregroundStyle(.white)
                    .frame(maxWidth: .infinity)
                    .padding(.top, 140)
                    .allowsHitTesting(false)
            }
            if client.isDemo {
                Text("DEMO")
                    .font(.caption.bold())
                    .padding(.horizontal, 14)
                    .padding(.vertical, 6)
                    .background(.orange, in: Capsule())
                    .foregroundStyle(.black)
                    .frame(maxWidth: .infinity)
                    .padding(.top, 36)
                    .allowsHitTesting(false)
            }
            if client.isOffline {
                VStack {
                    Spacer()
                    Text("Connection lost — reconnecting…")
                        .font(.title3.bold())
                        .padding(.horizontal, 24)
                        .padding(.vertical, 12)
                        .background(.red.opacity(0.85), in: Capsule())
                        .foregroundStyle(.white)
                        .padding(.bottom, 120)
                }
                .frame(maxWidth: .infinity)
                .allowsHitTesting(false)
            }
        }
        .onChange(of: wantsCameras, initial: true) { applyMotionLayout() }
        .onChange(of: isPanning) { applyMotionLayout() }
        .onChange(of: isZooming) { applyMotionLayout() }
        .task(id: chartVisit) {
            guard chartVisit.onStoppedBoat else { return }
            try? await Task.sleep(for: Self.chartTimeout)
            guard !Task.isCancelled else { return }
            isPanning = false
            isZooming = false
            camerasBig = true
        }
        .onChange(of: showOptions) { _, showing in
            guard !showing, zoomNext else { return }
            zoomNext = false
            Task {
                try? await Task.sleep(for: .milliseconds(400))
                isZooming = true
            }
        }
        .fullScreenCover(isPresented: $isZooming) { zoomPanel }
        .fullScreenCover(item: $fullScreenCamera) { cam in
            FullScreenCameraView(camera: cam)
        }
        // Play/Pause: stop panning if panning, otherwise toggle
        // cameras-big mode (works regardless of focus — while the map
        // has focus, directional input pans it, so on-screen buttons
        // can be unreachable). Menu backs out of panning/cameras-big,
        // and otherwise opens the options dialog — a wall chartplotter
        // shouldn't drop to the home screen on a stray Menu press, and
        // the dialog is the focus-reachable path to the floating
        // buttons' actions. The TV/Home button still leaves the app.
        .onPlayPauseCommand {
            if isPanning {
                isPanning = false
            } else if !(client.info?.cameras ?? []).isEmpty {
                camerasBig.toggle()
            }
        }
        .onExitCommand {
            if isPanning || camerasBig {
                isPanning = false
                camerasBig = false
            } else {
                showOptions = true
            }
        }
        .confirmationDialog("Options", isPresented: $showOptions) {
            Button("Zoom") { zoomNext = true }
            if zoomAdjust != 0 {
                Button("Automatic zoom") { zoomAdjust = 0 }
            }
            Button("Switch boat") { client.switchServer() }
            Button("Display: \(displayMode.next.rawValue)") {
                displayModeRaw = displayMode.next.rawValue
            }
            // tvOS has no call for this, and Apple's guidelines discourage it;
            // if App Review objects, this button is the thing to remove.
            Button("Quit app") { exit(0) }
            Button("Cancel", role: .cancel) {}
        }
        .onAppear {
            // A wall chartplotter must never hand the screen to the
            // screensaver.
            UIApplication.shared.isIdleTimerDisabled = true
        }
        .onDisappear {
            UIApplication.shared.isIdleTimerDisabled = false
        }
    }

    /// Horizontal strip of the basics — MFD-style label-over-value
    /// cells keep it much tighter than label/value rows.
    private var dataBar: some View {
        HStack(spacing: 0) {
            let cells = statCells
            if cells.isEmpty {
                if let err = client.lastError {
                    Text(err)
                        .font(.caption)
                        .foregroundStyle(.red)
                        .padding(.horizontal, 16)
                } else {
                    ProgressView()
                        .padding(.horizontal, 16)
                }
            }
            ForEach(Array(cells.enumerated()), id: \.offset) { i, cell in
                if i > 0 {
                    Rectangle()
                        .fill(.white.opacity(0.15))
                        .frame(width: 1, height: 44)
                }
                statCell(cell.0, cell.1, cell.2)
            }
        }
        .padding(.vertical, 10)
        .padding(.horizontal, 6)
        .background(.black.opacity(0.55), in: RoundedRectangle(cornerRadius: 14))
    }

    private var statCells: [(String, String, String?)] {
        guard let s = client.state else { return [] }
        var out: [(String, String, String?)] = []
        if let sog = s.sogKn {
            out.append(("SOG", String(format: "%.1f", sog), "kn"))
        }
        if let d = s.depthFt {
            out.append(("Depth", String(format: "%.0f", d), "ft"))
        }
        if let h = s.headingDeg {
            out.append(("HDG", String(format: "%03.0f°", h), nil))
        }
        if let c = s.cogDeg {
            out.append(("COG", String(format: "%03.0f°", c), nil))
        }
        return out
    }

    private func statCell(_ label: String, _ value: String, _ unit: String?) -> some View {
        VStack(alignment: .center, spacing: 2) {
            Text(label)
                .font(.caption2)
                .textCase(.uppercase)
                .foregroundStyle(.white.opacity(0.6))
            HStack(alignment: .firstTextBaseline, spacing: 3) {
                Text(value)
                    .font(.title3.monospacedDigit().bold())
                    .foregroundStyle(.white)
                if let unit {
                    Text(unit)
                        .font(.caption)
                        .foregroundStyle(.white.opacity(0.7))
                }
            }
        }
        .padding(.horizontal, 16)
    }

    /// One leg of the route summary: distance plus (with a usable
    /// speed) time to go.
    private struct RouteLeg {
        let nm: Double
        let seconds: Double?
    }

    /// Next-waypoint leg of the chartplotter route: straight-line from
    /// the boat to the first nav-service waypoint at averaged SOG — the
    /// web app's routeStats.next (marineMap.svelte). The N2K sensor's
    /// DTW is deliberately NOT used here: it describes the boat nav
    /// system's own active waypoint, which may be a different route
    /// altogether (see n2kLeg).
    private var nextLeg: RouteLeg? {
        guard let s = client.state, let wp = client.route?.waypoints?.first else { return nil }
        let nm = haversineNM(s.lat, s.lng, wp.lat, wp.lng)
        return RouteLeg(nm: nm, seconds: etaSeconds(nm))
    }

    /// The boat nav system's (N2K) active waypoint: its own DTW, timed
    /// at its own closing velocity. Independent of the nav-service
    /// route and shown as a separate block. Closing velocity is averaged
    /// the same way.
    private var n2kLeg: RouteLeg? {
        guard let nm = client.route?.distanceToWaypointNM, nm > 0 else { return nil }
        return RouteLeg(
            nm: nm, seconds: client.route?.etaSeconds(closingHistory: client.closingHistory))
    }

    /// Whole-route leg: the nav service's distance remaining when it
    /// reports one, else the next leg plus every remaining
    /// waypoint-to-waypoint hop; timed at averaged SOG. Only meaningful
    /// with 2+ waypoints — with one, it's identical to nextLeg.
    private var finalLeg: RouteLeg? {
        guard let wps = client.route?.waypoints, wps.count >= 2,
            var prev = wps.first, let first = nextLeg
        else { return nil }
        var total = first.nm
        if let served = client.route?.navDistanceRemainingNM {
            total = served
        } else {
            for wp in wps.dropFirst() {
                total += haversineNM(prev.lat, prev.lng, wp.lat, wp.lng)
                prev = wp
            }
        }
        return RouteLeg(nm: total, seconds: etaSeconds(total))
    }

    /// Seconds to cover `nm` at the averaged SOG (scaled window, blank
    /// while warming up or below 0.5 kn).
    private func etaSeconds(_ nm: Double) -> Double? {
        client.sogHistory.etaMinutes(minSpeed: 0.5) { nm / $0 * 60 }.map { $0 * 60 }
    }

    @ViewBuilder
    private var routePanel: some View {
        let wpCount = client.route?.waypoints?.count ?? 0
        VStack(alignment: .trailing, spacing: 6) {
            // Wall-clock now — the panel re-renders on every 1s state
            // poll, which keeps a minutes-resolution clock current.
            row("Now", Date().formatted(date: .omitted, time: .shortened))
            // Chartplotter route (magenta dashed line on the chart).
            if let next = nextLeg {
                panelDivider
                sectionHeader(client.route?.navRouteName ?? "Route", color: Color(red: 1, green: 0, blue: 1))
                if client.route?.navSuspended == true {
                    row("Status", "Paused")
                }
                row("Next", String(format: "%.2f nm", next.nm))
                if let s = next.seconds {
                    row("Time", Self.formatDuration(s))
                    row("ETA", Date(timeIntervalSinceNow: s).formatted(date: .omitted, time: .shortened))
                }
                if let final = finalLeg {
                    panelDivider
                    row("Final", String(format: "%.2f nm", final.nm))
                    if let s = final.seconds {
                        row("Time", Self.formatDuration(s))
                        row("ETA", Date(timeIntervalSinceNow: s).formatted(date: .omitted, time: .shortened))
                    }
                }
                if wpCount > 1 {
                    panelDivider
                    row("WPTS", "\(wpCount)")
                }
            }
            if let anchor = client.anchor, anchor.armed, let radius = anchor.radiusM {
                panelDivider
                sectionHeader("Anchor", color: anchor.alarm ? .red : .yellow)
                if let d = anchor.distanceM {
                    row("Dist", AnchorStatus.feet(d))
                }
                row("Limit", AnchorStatus.feet(radius))
            }
            // Boat nav system's own active waypoint (green line). A
            // different route from the one above, so its own block.
            if let n2k = n2kLeg {
                panelDivider
                sectionHeader("N2K WPT", color: .green)
                row("Dist", String(format: "%.2f nm", n2k.nm))
                if let v = client.route?.closingVelocityMS, v > 0.1 {
                    row("Closing", String(format: "%.1f kn", v * 1.94384))
                }
                if let s = n2k.seconds {
                    row("Time", Self.formatDuration(s))
                    row("ETA", Date(timeIntervalSinceNow: s).formatted(date: .omitted, time: .shortened))
                }
            }
        }
        .panelStyle()
    }

    /// Block title with a swatch matching that route's line on the chart.
    private func sectionHeader(_ title: String, color: Color) -> some View {
        HStack(spacing: 8) {
            RoundedRectangle(cornerRadius: 2)
                .fill(color)
                .frame(width: 22, height: 4)
            Text(title)
                .font(.caption.bold())
                .textCase(.uppercase)
                .foregroundStyle(color)
            Spacer(minLength: 0)
        }
        .frame(width: 250)
    }

    private var panelDivider: some View {
        Rectangle()
            .fill(.white.opacity(0.15))
            .frame(width: 250, height: 1)
            .padding(.vertical, 3)
    }

    private func row(_ label: String, _ value: String) -> some View {
        HStack(spacing: 12) {
            Text(label)
                .font(.caption)
                .textCase(.uppercase)
                .foregroundStyle(.white.opacity(0.6))
                .lineLimit(1)
                .fixedSize()
            Spacer(minLength: 0)
            Text(value)
                .font(.body.monospacedDigit().bold())
                .foregroundStyle(.white)
                .lineLimit(1)
                .fixedSize()
        }
        .frame(width: 250)
    }

    static func formatDuration(_ seconds: Double) -> String {
        let mins = Int((seconds / 60).rounded())
        if mins < 60 { return "\(mins) min" }
        return "\(mins / 60)h \(mins % 60)m"
    }
}

extension View {
    func panelStyle() -> some View {
        padding(16)
            .background(.black.opacity(0.75), in: RoundedRectangle(cornerRadius: 14))
            .foregroundStyle(.white)
    }
}
