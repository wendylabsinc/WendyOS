import Combine
import WendyHost
import WendyPlayback
import SwiftUI
import ImageIO

/// Presentation state for one camera. Route preview events here on the main actor
/// and embed a ``CameraFeedDisplay`` wherever the picture should appear.
@MainActor
public final class CameraFeed: ObservableObject, Identifiable {
    /// Stable identity of this feed across stream restarts.
    public let id = UUID()
    /// The device camera that supplies the stream.
    public let camera: HostCamera
    @_spi(Sites) public let decoder = H264AnnexBDecoder()
    /// Latest JPEG frame, if the stream currently delivers JPEG.
    @Published public private(set) var jpeg: CGImage?
    /// Latest thermal frame and sensor measurements, when available.
    @Published public private(set) var thermalFrame: ThermalCameraFrame?
    @Published var thermalScale: ThermalCameraScale = .counts
    /// JPEG and thermal events are already decoded. H.264 chunks can arrive
    /// indefinitely without producing a single picture.
    public var lastVideoReceivedAt: Date? {
        guard running else { return nil }
        if thermalFrame != nil { return thermalReceivedAt }
        return jpegReceivedAt ?? decoder.lastPresentedAt
    }
    private var lastH264ChunkAt: Date?
    private var jpegReceivedAt: Date?
    private var jpegSequence: UInt64 = 0
    /// Arrival time of the latest thermal frame. Only meaningful when ``thermalFrame`` is set.
    public private(set) var thermalReceivedAt = Date.distantPast
    /// True while this feed accepts events, including before the first frame arrives.
    @Published public private(set) var running = false
    /// Whether the running feed has produced an image.
    public var receivedVideo: Bool { running && (jpeg != nil || thermalFrame != nil || decoder.isDisplaying) }
    func playbackStatus(at now: Date = .now) -> String {
        guard running else { return "Paused" }
        if jpeg != nil || thermalFrame != nil, let received = lastVideoReceivedAt {
            return now.timeIntervalSince(received) >= 5 ? "Video stalled" : "Live"
        }
        if decoder.isDisplaying { return "Live" }
        return decoder.presentationState == .stalled ? "Video stalled" : "Connecting…"
    }
    /// Terminal error for the current stream, cleared by a pause or restart.
    @Published public private(set) var failure: WendyError?
    /// Message suitable for display alongside the feed.
    public private(set) var error: String? {
        get { failure?.message }
        set { failure = newValue.map { WendyError(message: $0) } }
    }
    /// Stream identifier used to discard events from previous subscriptions.
    public private(set) var stream: UInt64 = 0
    @_spi(Sites) public private(set) var manuallyPaused = false
    private var startedAt = Date.distantPast
    private var startAttempts = 0
    @_spi(Sites) public lazy var colorSource = SiteCameraColorSource(frame: { [weak self] in
        guard let self, self.running, !self.camera.thermal else { return nil }
        if let image = self.jpeg, let received = self.jpegReceivedAt {
            return SiteCameraColorFrame(image: image, received: received, sequence: self.jpegSequence)
        }
        return self.decoder.calibrationFrames.latestColor
    }, acquire: { [weak self] in
        self?.decoder.calibrationFrames.acquireColor() ?? UUID()
    }, release: { [weak self] token in
        self?.decoder.calibrationFrames.releaseColor(token)
    }, unavailableReason: { [weak self] in
        guard let self else { return "Camera unavailable." }
        if self.manuallyPaused { return "Camera paused. Resume its video to add color." }
        if let failure { return PresentedFailure(failure).message }
        return self.running ? nil : "Starting camera…"
    })

    /// Earliest suggested retry time, or nil after a manual pause or permanent failure.
    public var nextAutoStartDate: Date? {
        guard !manuallyPaused else { return nil }
        if let failure, !ConnectionRecovery.canRetry(failure) { return nil }
        if running {
            // Lazy camera grids keep subscriptions alive without a surface.
            // Transport activity can postpone that offscreen reconnect only.
            if !decoder.hasAttachedDisplay, let lastH264ChunkAt {
                return lastH264ChunkAt.addingTimeInterval(15)
            }
            return (lastVideoReceivedAt ?? startedAt).addingTimeInterval(15)
        }
        return startedAt.addingTimeInterval(min(30, pow(2, Double(min(startAttempts, 5)))))
    }

    /// Checks whether a missing or stalled stream is due for a retry.
    public func shouldAutoStart(at now: Date) -> Bool {
        nextAutoStartDate.map { now >= $0 } ?? false
    }

    /// Clears a manual pause without starting a new subscription.
    public func allowAutoplay() { manuallyPaused = false }

    /// Creates a paused feed for a camera discovered on the device.
    public init(camera: HostCamera) { self.camera = camera }

    /// Resets presentation state for an existing preview subscription.
    public func start(stream: UInt64) {
        manuallyPaused = false
        startedAt = Date()
        startAttempts += 1
        decoder.reset()
        decoder.beginPlayback()
        lastH264ChunkAt = nil
        jpeg = nil
        jpegReceivedAt = nil
        thermalFrame = nil
        self.stream = stream
        error = nil
        running = true
    }

    /// Clears the image and stops accepting events. The caller owns subscription cancellation.
    /// Pass `manually: true` to suppress automatic retries.
    public func pause(manually: Bool = false) {
        if manually { manuallyPaused = true }
        stream = 0
        running = false
        error = nil
        decoder.reset()
        jpeg = nil
        jpegReceivedAt = nil
        thermalFrame = nil
    }

    func fail(_ message: String, stream: UInt64) { fail(WendyError(message: message), stream: stream) }

    func fail(_ failure: WendyError, stream: UInt64) {
        guard running, self.stream == stream else { return }
        self.failure = failure
        running = false
        // Never leave a disconnected feed looking live.
        jpeg = nil
        thermalFrame = nil
        decoder.reset()
    }

    /// Pixel dimensions of the current video, independent of its presentation size.
    public var imageSize: (width: Int, height: Int)? {
        if let jpeg { return (jpeg.width, jpeg.height) }
        if let thermalFrame { return (thermalFrame.width, thermalFrame.height) }
        return decoder.imageSize
    }

    /// Most recent still image. H.264 supplies keyframes only while snapshots are requested.
    public var latestImage: CGImage? {
        thermalFrame?.image ?? jpeg ?? decoder.calibrationFrames.latestColor?.image
    }

    /// Requests H.264 keyframe snapshots. Pair each call with ``releaseSnapshots(_:)``
    /// so the decoder can stop the extra work when no readers remain.
    public func acquireSnapshots() -> UUID { decoder.calibrationFrames.acquireColor() }

    /// Stops producing snapshots for this reader without affecting the live display.
    public func releaseSnapshots(_ token: UUID) { decoder.calibrationFrames.releaseColor(token) }

    var resolution: String? {
        imageSize.map { "\($0.width) × \($0.height)" }
    }

    @_spi(Sites) public func calibrationFrame() -> CameraCalibrationFrame? {
        guard running else { return nil }
        if let jpeg, let jpegReceivedAt {
            return CameraCalibrationFrame.jpeg(jpeg, received: jpegReceivedAt, sequence: jpegSequence)
        }
        return decoder.calibrationFrames.latest
    }

    /// Applies a preview event if it belongs to the running stream.
    public func receive(_ event: BridgeEvent, at now: Date = .now) {
        guard running, stream == event.stream else { return }
        if case .cameraError(let message) = event.payload {
            fail(message, stream: event.stream)
        } else if case .thermal(let frame) = event.payload {
            lastH264ChunkAt = nil
            if decoder.presentationState != .idle { decoder.reset() }
            jpeg = nil
            jpegReceivedAt = nil
            thermalFrame = frame
            thermalReceivedAt = now
            startAttempts = 0
        } else if case .jpeg(let bytes) = event.payload {
            guard let source = CGImageSourceCreateWithData(bytes as CFData, nil),
                  let properties = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any],
                  let width = properties[kCGImagePropertyPixelWidth] as? Int,
                  let height = properties[kCGImagePropertyPixelHeight] as? Int,
                  width > 0, height > 0, width <= 8192, height <= 8192, width * height <= 32_000_000,
                  let image = CGImageSourceCreateImageAtIndex(source, 0, nil) else {
                fail("The camera sent an invalid JPEG frame.", stream: event.stream); return
            }
            lastH264ChunkAt = nil
            if decoder.presentationState != .idle { decoder.reset() }
            thermalFrame = nil
            jpeg = image
            jpegReceivedAt = now
            jpegSequence &+= 1
        } else if case .video(let bytes) = event.payload {
            if jpeg != nil { jpeg = nil; jpegReceivedAt = nil }
            if thermalFrame != nil { thermalFrame = nil }
            lastH264ChunkAt = now
            decoder.feed(bytes)
        }
    }
}

/// A live video or thermal surface. Subscription lifetime is controlled by the host.
public struct CameraFeedDisplay: View {
    @ObservedObject private var feed: CameraFeed
    private let open: (() -> Void)?

    /// Pass an action to handle taps on the picture, or omit it to leave taps to the parent.
    public init(feed: CameraFeed, open: (() -> Void)? = nil) {
        self.feed = feed
        self.open = open
    }

    public var body: some View {
        if let frame = feed.thermalFrame {
            ThermalCameraDisplay(feed: feed, frame: frame, open: open)
        } else {
            Group {
                if let image = feed.jpeg {
                    Image(decorative: image, scale: 1).resizable().scaledToFit()
                } else {
                    CameraSurface(player: feed.decoder).background(.black)
                }
            }
            .modifier(CameraFeedTap(open: open))
        }
    }
}

// Only displays given open take taps; others leave them to a parent's
// gesture or Button.
struct CameraFeedTap: ViewModifier {
    let open: (() -> Void)?
    @ViewBuilder func body(content: Content) -> some View {
        if let open {
            content.contentShape(Rectangle()).onTapGesture { open() }
        } else { content }
    }
}

#if os(macOS)
struct CameraWallView: View {
    @AppStorage("cameraWallTileWidth") private var tileWidth = 360.0
    @State private var actions = AsyncActions()
    @ObservedObject var model: AppModel

    var body: some View {
        actionContent.task { await actions.run() }
    }

    @ViewBuilder private var actionContent: some View {
        VStack(alignment: .leading, spacing: 16) {
            HStack {
                Label("Camera wall", systemImage: "rectangle.grid.2x2").font(.headline)
                Text(String(model.cameraFeeds.count) + " cameras").foregroundStyle(.secondary)
                Spacer()
                Slider(value: $tileWidth, in: 240...640) { Text("Camera size") }.frame(width: 120)
                    .help("Resize camera tiles. Drag a camera onto another to reorder.")
            }
            if let error = model.camerasErrorFailure {
                FailureView(title: "Could not load cameras", error: error) { actions.submit { await model.refreshDetails() } }
            } else if model.cameraFeeds.isEmpty {
                ContentUnavailableView("No cameras found", systemImage: "video.slash")
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
            } else {
                ScrollView {
                    LazyVGrid(columns: [GridItem(.adaptive(minimum: tileWidth), spacing: 16)], spacing: 16) {
                        ForEach(model.cameraFeeds) { feed in
                            CameraTile(feed: feed,
                                       play: { actions.submit { await model.playCamera(feed) } },
                                       pause: { model.pauseCamera(feed) })
                                .draggable(feed.camera.orderKey)
                                .dropDestination(for: String.self) { items, _ in
                                    guard let source = items.first else { return false }
                                    model.moveCamera(source, before: feed.camera.orderKey)
                                    return true
                                }
                                .contextMenu {
                                    if let first = model.cameraFeeds.first, first.id != feed.id {
                                        Button("Move to first") { model.moveCamera(feed.camera.orderKey, before: first.camera.orderKey) }
                                    }
                                }
                        }
                    }.padding(.bottom, 16)
                }
            }
        }
        .padding(.horizontal, 28).padding(.bottom, 12)
        .task { await model.showCameraWall() }
        .onDisappear { model.hideCameraWall() }
    }
}

private struct CameraTile: View {
    @ObservedObject var feed: CameraFeed
    let play: () -> Void
    let pause: () -> Void
    @StateObject private var fullscreen = CameraFullscreenController()

    var body: some View {
        CameraPlayer(feed: feed, play: play, pause: pause) {
            fullscreen.open(feed: feed, play: play, pause: pause)
        }
        .aspectRatio(4.0 / 3.0, contentMode: .fit)
        .clipShape(RoundedRectangle(cornerRadius: 12))
        .overlay(RoundedRectangle(cornerRadius: 12).strokeBorder(.quaternary))
        .onDisappear { fullscreen.close() }
    }
}

struct CameraPlayer: View {
    @ObservedObject var feed: CameraFeed
    let play: () -> Void
    let pause: () -> Void
    var isFullScreen = false
    let toggleFullScreen: () -> Void
    @State private var hovering = false
    @State private var showingDetails = false
    @FocusState private var focusedControl: Int?

    private var showControls: Bool { hovering || focusedControl != nil || !feed.running }

    private func status(at date: Date) -> String {
        if let error = feed.error {
            if error.localizedCaseInsensitiveContains("not sending video") { return "No video received" }
            // Its details equal its message, so the info button is hidden: show the reason here.
            if error.localizedCaseInsensitiveContains("sends vp8 video") { return PresentedFailure(error).message }
            return "Camera unavailable"
        }
        return feed.playbackStatus(at: date)
    }

    var body: some View {
        ZStack {
            Color.black
            CameraFeedDisplay(feed: feed)
            if feed.error != nil {
                Image(systemName: "video.slash")
                    .font(.system(size: 32, weight: .light)).foregroundStyle(.white.opacity(0.45))
            } else {
                if feed.running && !feed.receivedVideo {
                    ProgressView(feed.playbackStatus()).colorScheme(.dark)
                }
                Button(action: feed.running ? pause : play) {
                    Image(systemName: feed.running ? "pause.fill" : "play.fill")
                        .font(.system(size: 24, weight: .semibold)).foregroundStyle(.white)
                        .frame(width: 64, height: 64)
                        .background(.black.opacity(0.55), in: Circle())
                        .overlay(Circle().strokeBorder(.white.opacity(0.3)))
                        .contentShape(Circle())
                }
                .buttonStyle(.plain).focused($focusedControl, equals: 1)
                .accessibilityLabel((feed.running ? "Pause " : "Play ") + feed.camera.name)
                .help(feed.running ? "Pause video" : "Play video")
                .opacity(showControls ? 1 : 0)
                .allowsHitTesting(showControls)
            }
        }
        .overlay(alignment: .bottom) {
            HStack(alignment: .center, spacing: 12) {
                VStack(alignment: .leading, spacing: 4) {
                    Text(feed.camera.name).font(.headline).lineLimit(2).help(feed.camera.name)
                    TimelineView(.periodic(from: .now, by: 1)) { context in
                        Text(status(at: context.date)).font(.caption).foregroundStyle(.white.opacity(0.7))
                    }
                }.frame(maxWidth: .infinity, alignment: .leading)
                if let error = feed.failure {
                    Button("Retry", action: play).buttonStyle(.bordered)
                    let failure = PresentedFailure(error)
                    if failure.details != failure.message {
                        Button { showingDetails = true } label: { Image(systemName: "info.circle") }
                            .buttonStyle(.plain).help("Camera error details")
                            .accessibilityLabel("Camera error details")
                            .popover(isPresented: $showingDetails) {
                                ScrollView { Text(failure.details).font(.caption.monospaced()).textSelection(.enabled).padding(16) }
                                    .frame(width: 360, height: 180)
                            }
                    }
                }
                Button(action: toggleFullScreen) {
                    Image(systemName: isFullScreen ? "arrow.down.right.and.arrow.up.left" : "arrow.up.left.and.arrow.down.right")
                        .font(.system(size: 15, weight: .semibold))
                        .frame(width: 32, height: 32).contentShape(Rectangle())
                }
                .buttonStyle(.plain).focused($focusedControl, equals: 2)
                .accessibilityLabel((isFullScreen ? "Exit full screen " : "Full screen ") + feed.camera.name)
                .help(isFullScreen ? "Exit full screen" : "Full screen")
                .opacity(showControls ? 1 : 0).allowsHitTesting(showControls)
            }
            .foregroundStyle(.white).padding(16).padding(.top, 28)
            .background(LinearGradient(colors: [.clear, .black.opacity(0.85)], startPoint: .top, endPoint: .bottom))
            .opacity(feed.thermalFrame == nil || showControls ? 1 : 0)
            .allowsHitTesting(feed.thermalFrame == nil || showControls)
        }
        .clipped().onHover { hovering = $0 }
        .animation(.easeInOut(duration: 0.15), value: showControls)
    }
}

@MainActor
final class CameraFullscreenController: NSObject, ObservableObject, NSWindowDelegate {
    private var window: NSWindow?

    func open(feed: CameraFeed, play: @escaping () -> Void, pause: @escaping () -> Void) {
        if let window { window.makeKeyAndOrderFront(nil); return }
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 960, height: 720),
                              styleMask: [.titled, .closable, .resizable], backing: .buffered, defer: false)
        window.title = feed.camera.name
        window.backgroundColor = .black
        window.isReleasedWhenClosed = false
        window.collectionBehavior = [.fullScreenPrimary]
        window.delegate = self
        window.contentView = NSHostingView(rootView:
            CameraPlayer(feed: feed, play: play, pause: pause, isFullScreen: true) { [weak self] in self?.close() }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .onExitCommand { [weak self] in self?.close() })
        self.window = window
        window.center()
        window.makeKeyAndOrderFront(nil)
        window.toggleFullScreen(nil)
    }
    func close() { window?.close() }
    func windowDidExitFullScreen(_ notification: Notification) { close() }
    func windowWillClose(_ notification: Notification) {
        window?.contentView = nil
        window = nil
    }
}

#endif
