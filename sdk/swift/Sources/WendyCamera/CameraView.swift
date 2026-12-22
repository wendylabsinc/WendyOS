import WendyPlayback
import Observation
import SwiftUI

/// A reusable H.264 player for SwiftUI. Pass a connected device to let the
/// view manage its own stream, or supply a player to control the stream yourself.
public struct CameraView: View {
    private enum Source {
        case managed(Device, String)
        case external(CameraPlayer)
    }

    private let source: Source
    private let onFailure: ((CameraError) -> Void)?

    /// An empty ID is valid only if exactly one camera is available.
    /// The caller retains control of the device connection and sign-in.
    public init(device: Device, cameraID: String = "", onFailure: ((CameraError) -> Void)? = nil) {
        source = .managed(device, cameraID)
        self.onFailure = onFailure
    }

    public init(device: Device, camera: Camera, onFailure: ((CameraError) -> Void)? = nil) {
        self.init(device: device, cameraID: camera.id, onFailure: onFailure)
    }

    public init(player: CameraPlayer) {
        source = .external(player)
        onFailure = nil
    }

    private struct Identity: Hashable {
        let device: ObjectIdentifier
        let id: String
    }

    public var body: some View {
        switch source {
        case let .external(player):
            CameraSurface(player: player)
        case let .managed(device, id):
            ManagedCamera(device: device, cameraID: id, onFailure: onFailure)
                .id(Identity(device: ObjectIdentifier(device), id: id))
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
        case failed(CameraError)
    }

    public let player = CameraPlayer()
    public private(set) var state = State.idle
    private var opening: Task<CameraStream, Error>?
    private var stream: CameraStream?
    private var generation = 0

    public init() {}

    public func stop() {
        generation &+= 1
        opening?.cancel()
        opening = nil
        stream?.close()
        stream = nil
        player.reset()
        state = .idle
    }

    public func play(device: Device, cameraID: String = "") async {
        guard !Task.isCancelled else { return }
        stop()
        let token = generation
        state = .opening
        defer {
            if generation == token {
                opening = nil
                stream = nil
                if Task.isCancelled { stop() }
            }
        }
        do {
            let request = Task { try await device.open(cameraID) }
            opening = request
            let feed = try await withTaskCancellationHandler {
                try await request.value
            } onCancel: {
                request.cancel()
            }
            defer { feed.close() }
            guard generation == token else { return }
            opening = nil
            stream = feed
            for try await chunk in feed {
                guard generation == token, !Task.isCancelled else { return }
                player.feed(chunk)
                if state == .opening, player.isDisplaying { state = .playing }
            }
        } catch {
            guard generation == token, !Task.isCancelled else { return }
            player.reset()
            state = .failed(error as? CameraError ?? .failed)
        }
    }
}

private struct ManagedCamera: View {
    let device: Device
    let cameraID: String
    let onFailure: ((CameraError) -> Void)?
    @Environment(\.scenePhase) private var phase
    @State private var playback = CameraPlayback()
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
                case .playing:
                    EmptyView()
                case .failed(let error):
                    VStack {
                        Text(error.localizedDescription)
                        if error == .restart || error == .disconnected || error == .failed {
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
