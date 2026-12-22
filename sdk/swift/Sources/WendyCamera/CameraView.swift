import WendyPlayback
import Observation
import SwiftUI

/// A reusable H.264 player for SwiftUI. Pass a connected device to let the
/// view manage its own stream, or supply a player to control the stream yourself.
public struct CameraView: View {
    private enum Source {
        case managed(Device, String, CameraPlayback?)
        case external(CameraPlayer)
    }

    private let source: Source
    private let onFailure: ((CameraError) -> Void)?

    /// An empty ID is valid only if exactly one camera is available.
    /// The caller retains control of the device connection and sign-in.
    public init(device: Device, cameraID: String = "", playback: CameraPlayback? = nil, onFailure: ((CameraError) -> Void)? = nil) {
        source = .managed(device, cameraID, playback)
        self.onFailure = onFailure
    }

    public init(device: Device, camera: Camera, playback: CameraPlayback? = nil, onFailure: ((CameraError) -> Void)? = nil) {
        self.init(device: device, cameraID: camera.id, playback: playback, onFailure: onFailure)
    }

    public init(player: CameraPlayer) {
        source = .external(player)
        onFailure = nil
    }

    private struct Identity: Hashable {
        let device: ObjectIdentifier
        let id: String
        let controller: ObjectIdentifier?
    }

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

/// An observable player for custom controls. Run play in a SwiftUI task.
/// Cancellation closes only this subscription. The device can have other viewers.
@MainActor
@Observable
public final class CameraPlayback {
    public enum State: Equatable, Sendable {
        case idle
        case opening
        case playing
        case stalled
        case recovering
        case failed(CameraError)
    }

    public let player: CameraPlayer

    public let restartOnStall: Bool

    /// Playing requires renderer progress. By default a stalled subscription
    /// stays open and can resume when the renderer makes progress again.
    public var state: State {
        if phase == .opening || phase == .recovering {
            switch player.presentationState {
            case .playing: return .playing
            case .stalled: return .stalled
            case .opening, .idle: break
            }
        }
        return phase
    }

    private var phase = State.idle
    private var opening: Task<CameraStream, Error>?
    private var stream: CameraStream?
    private var generation = 0

    /// Opt into a single automatic restart per stall. A second timeout
    /// without an intervening picture requires a manual retry.
    public init(stallTimeout: Duration = .seconds(5), restartOnStall: Bool = false) {
        self.restartOnStall = restartOnStall
        player = CameraPlayer(sink: DisplayOnly(), stallTimeout: stallTimeout)
    }

    public func stop() {
        generation &+= 1
        opening?.cancel()
        opening = nil
        stream?.close()
        stream = nil
        player.reset()
        phase = .idle
    }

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
                phase = .failed(error as? CameraError ?? .failed)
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
        throw CameraError.disconnected
    }
}

private struct ManagedCamera: View {
    let device: Device
    let cameraID: String
    let controller: CameraPlayback?
    let onFailure: ((CameraError) -> Void)?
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
