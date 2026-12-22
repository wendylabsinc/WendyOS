import AVFoundation
import SwiftUI

/// A display surface for a player. The caller owns the stream and playback task.
public struct CameraView {
    private let player: CameraPlayer

    public init(player: CameraPlayer) { self.player = player }
}

#if os(macOS)
extension CameraView: NSViewRepresentable {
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
extension CameraView: UIViewRepresentable {
    private final class Display: UIView {
        override class var layerClass: AnyClass { AVSampleBufferDisplayLayer.self }
    }

    public func makeUIView(context: Context) -> UIView { Display() }

    public func updateUIView(_ view: UIView, context: Context) {
        if let layer = view.layer as? AVSampleBufferDisplayLayer { context.coordinator.bind(player, to: layer) }
    }
}
#endif

extension CameraView {
    @MainActor public final class Coordinator {
        private weak var current: CameraPlayer?

        fileprivate func bind(_ player: CameraPlayer, to layer: AVSampleBufferDisplayLayer) {
            guard current !== player else { return }
            current?.detach(layer: layer)
            player.attach(layer: layer)
            current = player
        }
    }

    public func makeCoordinator() -> Coordinator { Coordinator() }
}
