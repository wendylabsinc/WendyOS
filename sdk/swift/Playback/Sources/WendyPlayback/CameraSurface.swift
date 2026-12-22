import AVFoundation
import SwiftUI

/// A SwiftUI view that attaches a display to a ``VideoDecoder`` on the main actor.
///
/// Keep the same player across view updates. Removing a surface detaches only its display. The
/// owner remains responsible for cancelling the stream and resetting the player.
@MainActor public struct CameraSurface<Sink: Keyframes> {
    private let player: VideoDecoder<Sink>

    /// Displays the supplied player. Multiple surfaces may share a player.
    public init(player: VideoDecoder<Sink>) { self.player = player }
}

#if os(macOS)
extension CameraSurface: NSViewRepresentable {
    /// Creates a macOS view backed by a video display layer.
    public func makeNSView(context: Context) -> NSView {
        let view = NSView()
        view.layer = AVSampleBufferDisplayLayer()
        view.wantsLayer = true
        return view
    }

    /// Detaches the macOS display when SwiftUI removes this view.
    public static func dismantleNSView(_ view: NSView, coordinator: Coordinator) {
        coordinator.unbind()
    }

    /// Rebinds the macOS display if the player changes.
    public func updateNSView(_ view: NSView, context: Context) {
        if let layer = view.layer as? AVSampleBufferDisplayLayer { context.coordinator.bind(player, to: layer) }
    }
}
#else
extension CameraSurface: UIViewRepresentable {
    private final class Display: UIView {
        override class var layerClass: AnyClass { AVSampleBufferDisplayLayer.self }
    }

    /// Creates an iOS view backed by a video display layer.
    public func makeUIView(context: Context) -> UIView { Display() }

    /// Detaches the iOS display when SwiftUI removes this view.
    public static func dismantleUIView(_ view: UIView, coordinator: Coordinator) {
        coordinator.unbind()
    }

    /// Rebinds the iOS display if the player changes.
    public func updateUIView(_ view: UIView, context: Context) {
        if let layer = view.layer as? AVSampleBufferDisplayLayer { context.coordinator.bind(player, to: layer) }
    }
}
#endif

extension CameraSurface {
    /// Tracks the player and layer bound to this surface across SwiftUI updates.
    @MainActor public final class Coordinator {
        private weak var current: VideoDecoder<Sink>?

        private weak var currentLayer: AVSampleBufferDisplayLayer?

        func unbind() {
            if let currentLayer { current?.detach(layer: currentLayer) }
            currentLayer = nil
            current = nil
        }

        func bind(_ player: VideoDecoder<Sink>, to layer: AVSampleBufferDisplayLayer) {
            guard current !== player || currentLayer !== layer else { return }
            unbind()
            currentLayer = layer
            player.attach(layer: layer)
            current = player
        }
    }

    /// Creates the binding for this surface’s display.
    public func makeCoordinator() -> Coordinator { Coordinator() }
}
