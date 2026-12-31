import SwiftUI

/// Fetches camera frames, never with two requests open for one camera.
@MainActor
enum CameraFetcher {
    private static var inFlight: [URL: Task<Data?, Never>] = [:]

    /// Apart from the boat data's session, so frames can't hold up those
    /// polls, and with a timeout short enough that one lost request doesn't
    /// freeze the picture for a minute.
    private static let session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 5
        config.urlCache = nil
        return URLSession(configuration: config)
    }()

    /// The next frame, or nil if the request failed. Shares a request that is
    /// already open. The request outlives a cancelled caller, because the boat
    /// can still be working on it when full screen takes over from the grid.
    static func frame(from url: URL) async -> Data? {
        if let open = inFlight[url] { return await open.value }
        let request = Task { () -> Data? in
            defer { inFlight[url] = nil }
            guard let (data, resp) = try? await session.data(from: url),
                (resp as? HTTPURLResponse)?.statusCode == 200
            else { return nil }
            return data
        }
        inFlight[url] = request
        return await request.value
    }
}

/// Polls a display-API camera endpoint (/api/camera/{name}.jpg) fast enough
/// to look like video, one request at a time. The boat answers in a few milliseconds and the cameras
/// run at about 30 fps, so the wait between polls is nearly all of the lag.
struct PolledCameraImage: View {
    let url: URL
    var fps: Double = 4
    /// Holds the last frame and stops polling, for a camera that is covered.
    var paused = false

    @State private var image: UIImage?

    private struct PollID: Equatable {
        let url: URL
        let paused: Bool
    }

    var body: some View {
        ZStack {
            Color.black
            if let image {
                Image(uiImage: image)
                    .resizable()
                    .scaledToFill()
            } else {
                ProgressView()
            }
        }
        .task(id: PollID(url: url, paused: paused)) {
            if !paused { await poll() }
        }
    }

    private func poll() async {
        let clock = ContinuousClock()
        let interval = Duration.seconds(1 / fps)
        var last: Data?
        while !Task.isCancelled {
            let start = clock.now
            guard let data = await CameraFetcher.frame(from: url)
            else {
                try? await Task.sleep(for: .seconds(1))
                continue
            }
            let fetch = clock.now - start
            if data != last {
                last = data
                // Decoded off the main thread, which would otherwise do it
                // while drawing and stutter.
                if let frame = await UIImage(data: data)?.byPreparingForDisplay(),
                    !Task.isCancelled
                {
                    image = frame
                }
            }
            // Rest at least as long as the fetch took, so a slow boat
            // computer or weak Wi-Fi gets a lower rate, not a constant load.
            let next = start + max(interval, fetch * 2)
            try? await Task.sleep(until: next, clock: clock)
        }
    }
}

struct CameraID: Identifiable {
    let name: String
    var id: String { name }
}

/// Bottom-of-chart thumbnail row; click a camera to go full screen.
struct CameraRow: View {
    @EnvironmentObject var client: ChartplotterClient
    @Binding var fullScreen: CameraID?

    var body: some View {
        HStack(spacing: 24) {
            ForEach(client.info?.cameras ?? [], id: \.self) { name in
                if let url = client.cameraURL(name) {
                    Button {
                        fullScreen = CameraID(name: name)
                    } label: {
                        PolledCameraImage(url: url, paused: fullScreen != nil)
                            .frame(width: 320, height: 180)
                            .clipShape(RoundedRectangle(cornerRadius: 12))
                            .overlay(alignment: .bottomLeading) {
                                Text(name)
                                    .font(.caption.bold())
                                    .padding(.horizontal, 10)
                                    .padding(.vertical, 4)
                                    .background(.black.opacity(0.6), in: Capsule())
                                    .foregroundStyle(.white)
                                    .padding(8)
                            }
                    }
                    .buttonStyle(.card)
                }
            }
        }
    }
}

/// Cameras-big mode: the cameras fill the screen in two columns, each still
/// selectable for single full screen. With an odd number of cameras the chart
/// takes the spare cell; otherwise it is a corner inset (see ChartScreen).
struct CameraGridView<Chart: View>: View {
    @EnvironmentObject var client: ChartplotterClient
    @Binding var fullScreen: CameraID?
    /// Leaves cameras-big mode, for a press on the chart cell.
    let showChart: () -> Void
    @ViewBuilder let chart: () -> Chart

    private let gap: CGFloat = 6

    static func hasSpareCell(cameras: Int) -> Bool { cameras % 2 == 1 }

    var body: some View {
        let names = client.info?.cameras ?? []
        let rows = max(1, (names.count + 1) / 2)
        GeometryReader { geo in
            let w = (geo.size.width - gap) / 2
            let h = (geo.size.height - gap * CGFloat(rows - 1)) / CGFloat(rows)
            VStack(spacing: gap) {
                ForEach(0..<rows, id: \.self) { row in
                    HStack(spacing: gap) {
                        ForEach(names.dropFirst(row * 2).prefix(2), id: \.self) { name in
                            cell(name).frame(width: w, height: h)
                        }
                        if row == rows - 1, Self.hasSpareCell(cameras: names.count) {
                            Button(action: showChart) {
                                chart().frame(width: w, height: h)
                            }
                            .buttonStyle(.card)
                        }
                    }
                }
            }
        }
        .background(Color.black)
    }

    @ViewBuilder
    private func cell(_ name: String) -> some View {
        if let url = client.cameraURL(name) {
            Button {
                fullScreen = CameraID(name: name)
            } label: {
                // An overlay, so the picture's own shape can't resize the cell.
                Color.black
                    .overlay {
                        PolledCameraImage(url: url, fps: 10, paused: fullScreen != nil)
                    }
                    .clipped()
                    .overlay(alignment: .bottomLeading) {
                        Text(name)
                            .font(.caption.bold())
                            .padding(.horizontal, 10)
                            .padding(.vertical, 4)
                            .background(.black.opacity(0.6), in: Capsule())
                            .foregroundStyle(.white)
                            // Clear of the edge that many TVs crop.
                            .padding(.horizontal, 48)
                            .padding(.vertical, 28)
                    }
            }
            .buttonStyle(.card)
        }
    }
}

/// Full-screen camera; Menu / back returns to the chart.
struct FullScreenCameraView: View {
    let camera: CameraID
    @EnvironmentObject var client: ChartplotterClient
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        ZStack(alignment: .topLeading) {
            Color.black.ignoresSafeArea()
            if let url = client.cameraURL(camera.name) {
                PolledCameraImage(url: url, fps: 10)
                    .ignoresSafeArea()
            }
            Text(camera.name)
                .font(.title3.bold())
                .padding(.horizontal, 16)
                .padding(.vertical, 8)
                .background(.black.opacity(0.6), in: Capsule())
                .foregroundStyle(.white)
                .padding(40)
        }
        .focusable()
        .onExitCommand { dismiss() }
    }
}
