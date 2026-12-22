import AVFoundation
import SwiftUI

/// A display surface for a player. The caller owns the stream and playback task.
public struct CameraSurface<Sink: Keyframes> {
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

    public func updateUIView(_ view: UIView, context: Context) {
        if let layer = view.layer as? AVSampleBufferDisplayLayer { context.coordinator.bind(player, to: layer) }
    }
}
#endif

extension CameraSurface {
    @MainActor public final class Coordinator {
        private weak var current: VideoDecoder<Sink>?

        func bind(_ player: VideoDecoder<Sink>, to layer: AVSampleBufferDisplayLayer) {
            guard current !== player else { return }
            current?.detach(layer: layer)
            player.attach(layer: layer)
            current = player
        }
    }

    public func makeCoordinator() -> Coordinator { Coordinator() }
}
