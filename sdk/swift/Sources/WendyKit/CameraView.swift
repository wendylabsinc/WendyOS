import WendyPlayback
import Observation
import SwiftUI

/// Displays live H.264 video in SwiftUI.
///
/// ```swift
/// CameraView(device: device, camera: camera)
///     .aspectRatio(16.0 / 9.0, contentMode: .fit)
/// ```
///
/// A device-backed view manages its own stream. Changing devices or cameras,
/// removing the view or entering the background ends that subscription.
/// The view opens a new stream when it returns. Your app owns the device
/// connection and handles sign-in.
public struct CameraView: View {
    private enum Source {
        case managed(Device, String, CameraPlayback?)
        case external(CameraPlayer)
    }

    private let source: Source
    private let onFailure: ((WendyClientError) -> Void)?

    /// Plays a camera selected by stable ID.
    ///
    /// - Parameters:
    ///   - device: A connected device shared with any other viewers.
    ///   - cameraID: The stable ID, or an empty string to select the only eligible camera.
    ///   - playback: A dedicated controller for custom state or recovery policy.
    ///     By default the view creates its own.
    ///   - onFailure: Receives terminal playback failures on the main actor.
    public init(device: Device, cameraID: String = "", playback: CameraPlayback? = nil, onFailure: ((WendyClientError) -> Void)? = nil) {
        source = .managed(device, cameraID, playback)
        self.onFailure = onFailure
    }

    /// Plays a camera from the device inventory.
    ///
    /// - Parameters:
    ///   - device: The connection that supplied the inventory.
    ///   - camera: The camera to resolve by stable ID when playback starts.
    ///   - playback: An optional controller dedicated to this viewer.
    ///   - onFailure: Receives terminal playback failures on the main actor.
    public init(device: Device, camera: Camera, playback: CameraPlayback? = nil, onFailure: ((WendyClientError) -> Void)? = nil) {
        self.init(device: device, cameraID: camera.id, playback: playback, onFailure: onFailure)
    }

    /// Displays an externally driven player without opening a subscription.
    ///
    /// - Parameter player: The decoder your app feeds and resets. The caller
    ///   controls its lifetime, cancellation and error presentation.
    public init(player: CameraPlayer) {
        source = .external(player)
        onFailure = nil
    }

    private struct Identity: Hashable {
        let device: ObjectIdentifier
        let id: String
        let controller: ObjectIdentifier?
    }

    /// The video surface and, for managed playback, status and retry controls.
    public var body: some View {
        switch source {
        case let .external(player):
            CameraSurface(player: player)
        case let .managed(device, id, playback):
            ManagedCamera(device: device, cameraID: id, controller: playback, onFailure: onFailure)
                .id(Identity(device: ObjectIdentifier(device), id: id, controller: playback.map(ObjectIdentifier.init)))
        }
    }
}

/// Controls one viewer and exposes renderer progress on the main actor.
///
/// Supply this controller to a managed ``CameraView`` to observe playback.
/// For a custom lifecycle, display ``player`` with ``CameraView/init(player:)``
/// and call ``play(device:cameraID:)`` from a SwiftUI task. Choose one owner
/// per controller because starting playback replaces any previous subscription.
@MainActor
@Observable
public final class CameraPlayback {
    /// The current phase of one playback attempt.
    public enum State: Equatable, Sendable {
        /// No playback attempt is active.
        case idle
        /// Waiting for the stream or the first displayed picture.
        case opening
        /// The renderer is presenting pictures.
        case playing
        /// The renderer has stopped progressing for the configured timeout.
        case stalled
        /// A replacement subscription is starting after a stall.
        case recovering
        /// Playback ended with the associated error. A new attempt is required.
        case failed(WendyClientError)
    }

    /// The decoder for this controller. Attach a display surface to observe progress.
    public let player: CameraPlayer

    /// Whether a stall automatically triggers one attempt to reopen the subscription.
    public let restartOnStall: Bool

    /// The observable playback phase, including renderer progress.
    ///
    /// Receiving bytes alone does not establish playback. With automatic restart
    /// disabled, a stalled stream remains open and can return to playing.
    public var state: State {
        if phase == .opening || phase == .recovering {
            switch player.presentationState {
            case .playing: return .playing
            case .stalled: return .stalled
            case .opening, .idle: break
            @unknown default: break
            }
        }
        return phase
    }

    private var phase = State.idle
    private var opening: Task<CameraStream, Error>?
    private var stream: CameraStream?
    private var generation = 0

    /// Creates an idle player with a renderer progress timeout.
    ///
    /// - Parameters:
    ///   - stallTimeout: How long to wait for display progress after opening a stream
    ///     or presenting a picture. Defaults to five seconds.
    ///   - restartOnStall: Reopen once per stall. A second timeout before a new
    ///     picture appears ends playback with ``WendyClientError/stalled``.
    public init(stallTimeout: Duration = .seconds(5), restartOnStall: Bool = false) {
        self.restartOnStall = restartOnStall
        player = CameraPlayer(sink: DisplayOnly(), stallTimeout: stallTimeout)
    }

    /// Cancels opening or reading, clears the display and returns to idle. Other viewers continue.
    public func stop() {
        generation &+= 1
        opening?.cancel()
        opening = nil
        stream?.close()
        stream = nil
        player.reset()
        phase = .idle
    }

    /// Replaces any previous subscription and plays until stopped, cancelled or failed.
    ///
    /// Observe ``state`` for errors. Cancelling the task closes just this
    /// subscription. Use a separate controller for each simultaneous viewer.
    ///
    /// - Parameters:
    ///   - device: The connected device to read from.
    ///   - cameraID: The stable ID to select, or an empty string for the only eligible camera.
    public func play(device: Device, cameraID: String = "") async {
        guard !Task.isCancelled else { return }
        stop()
        let token = generation
        phase = .opening
        defer {
            if generation == token {
                opening = nil
                stream = nil
                if Task.isCancelled { stop() }
            }
        }
        while generation == token && !Task.isCancelled {
            do {
                try await subscribe(device: device, cameraID: cameraID, token: token)
            } catch {
                guard generation == token, !Task.isCancelled else { return }
                if restartOnStall && player.presentationState == .stalled {
                    if phase == .recovering && player.lastPresentedAt == nil {
                        player.reset()
                        phase = .failed(.stalled)
                        return
                    }
                    phase = .stalled
                    do { try await Task.sleep(for: .milliseconds(500)) } catch { return }
                    guard generation == token else { return }
                    player.reset()
                    phase = .recovering
                    continue
                }
                player.reset()
                phase = .failed(error as? WendyClientError ?? .failed)
                return
            }
        }
    }

    private func subscribe(device: Device, cameraID: String, token: Int) async throws {
        let request = Task { try await device.open(cameraID) }
        opening = request
        let feed = try await withTaskCancellationHandler {
            try await request.value
        } onCancel: {
            request.cancel()
        }
        defer {
            feed.close()
            if generation == token { stream = nil }
        }
        try Task.checkCancellation()
        guard generation == token else { return }
        opening = nil
        stream = feed
        player.beginPlayback { [weak feed, restartOnStall] in
            // Closing interrupts a blocked native read even with no new bytes.
            if restartOnStall { feed?.close() }
        }
        for try await chunk in feed {
            guard generation == token, !Task.isCancelled else { return }
            player.feed(chunk)
        }
        throw WendyClientError.disconnected
    }
}

private struct ManagedCamera: View {
    let device: Device
    let cameraID: String
    let controller: CameraPlayback?
    let onFailure: ((WendyClientError) -> Void)?
    @Environment(\.scenePhase) private var phase
    @State private var ownedPlayback = CameraPlayback()
    private var playback: CameraPlayback { controller ?? ownedPlayback }
    @State private var attempt = 0

    var body: some View {
        ZStack {
            Color.black
            if phase != .background {
                CameraSurface(player: playback.player)
                    .task(id: attempt) {
                        await playback.play(device: device, cameraID: cameraID)
                        if !Task.isCancelled, case .failed(let error) = playback.state {
                            onFailure?(error)
                        }
                    }
                switch playback.state {
                case .idle, .opening:
                    ProgressView("Opening camera…")
                case .stalled:
                    VStack {
                        Text("Video stalled")
                        if !playback.restartOnStall {
                            Button("Retry") { attempt += 1 }
                        }
                    }
                    .padding()
                    .background(.black)
                case .recovering:
                    ProgressView("Reconnecting camera…")
                case .playing:
                    EmptyView()
                case .failed(let error):
                    VStack {
                        Text(error.localizedDescription)
                        if error == .restart || error == .disconnected || error == .stalled || error == .failed {
                            Button("Retry") { attempt += 1 }
                        }
                    }
                    .padding()
                    .background(.black)
                }
            }
        }
        .environment(\.colorScheme, .dark)
    }
}
