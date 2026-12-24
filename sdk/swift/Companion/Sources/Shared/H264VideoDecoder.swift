import WendyPlayback

extension H264CalibrationFrames: Keyframes {}
@available(macOS 15.0, *)
@_spi(Sites) public typealias H264AnnexBDecoder = VideoDecoder<H264CalibrationFrames>
@available(macOS 15.0, *)
@_spi(Sites) extension VideoDecoder where Sink == H264CalibrationFrames {
    public convenience init() { self.init(sink: H264CalibrationFrames()) }
}
