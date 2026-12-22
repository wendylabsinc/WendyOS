import AVFoundation
import SwiftUI

/// A display surface for a player. The caller owns the stream and playback task.
@MainActor public struct CameraSurface<Sink: Keyframes> {
    private let player: VideoDecoder<Sink>

    public init(player: VideoDecoder<Sink>) { self.player = player }
}

#if os(macOS)
extension CameraSurface: NSViewRepresentable {
    public func makeNSView(context: Context) -> NSView {
        let view = NSView()
        view.layer = AVSampleBufferDisplayLayer()
        view.wantsLayer = true
        return view
    }

    public static func dismantleNSView(_ view: NSView, coordinator: Coordinator) {
        coordinator.unbind()
    }

    public func updateNSView(_ view: NSView, context: Context) {
        if let layer = view.layer as? AVSampleBufferDisplayLayer { context.coordinator.bind(player, to: layer) }
    }
}
#else
extension CameraSurface: UIViewRepresentable {
    private final class Display: UIView {
        override class var layerClass: AnyClass { AVSampleBufferDisplayLayer.self }
    }

    public func makeUIView(context: Context) -> UIView { Display() }

    public static func dismantleUIView(_ view: UIView, coordinator: Coordinator) {
        coordinator.unbind()
    }

    public func updateUIView(_ view: UIView, context: Context) {
        if let layer = view.layer as? AVSampleBufferDisplayLayer { context.coordinator.bind(player, to: layer) }
    }
}
#endif

extension CameraSurface {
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

    public func makeCoordinator() -> Coordinator { Coordinator() }
}
