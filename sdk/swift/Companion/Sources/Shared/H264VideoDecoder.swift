import WendyPlayback

extension H264CalibrationFrames: Keyframes {}
@available(macOS 15.0, *)
typealias H264AnnexBDecoder = VideoDecoder<H264CalibrationFrames>
@available(macOS 15.0, *)
extension VideoDecoder where Sink == H264CalibrationFrames {
    convenience init() { self.init(sink: H264CalibrationFrames()) }
}
