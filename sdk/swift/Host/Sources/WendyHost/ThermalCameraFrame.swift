import Foundation
@_spiOnly import CWendyHost
import CoreGraphics

/// A colorized thermal image and its extrema. The image and measurements may have different update
/// rates. Check ``summaryIsFresh(at:)`` before displaying a temperature summary.
public struct ThermalCameraFrame: Sendable {
    /// A pixel in the source image and its sensor count or reported temperature.
    public struct Point: Sendable {
        /// Zero-based column in the source image.
        public let x: Int
        /// Zero-based row in the source image.
        public let y: Int
        /// Sensor count for frame extrema. Summary points carry Celsius instead and leave this
        /// value at zero.
        public let raw: UInt16
        /// Temperature supplied for summary points. Frame extrema carry raw counts.
        public var celsius: Double? = nil
    }

    /// Colorized image suitable for display. Use the measurement fields for temperature readings.
    public let image: CGImage
    /// Pixel with the lowest raw reading in this frame.
    public let coldest: Point
    /// Pixel with the highest raw reading in this frame.
    public let hottest: Point
    /// Source timestamp of the image in nanoseconds.
    public let timestampNanoseconds: UInt64
    /// Optional scale for converting a raw count to kelvin. Multiply the count by this scale, then
    /// add ``kelvinOffset``.
    public let kelvinPerCount: Double?
    /// Offset in kelvin to add to a scaled raw count.
    public let kelvinOffset: Double
    /// Whether the source permits an alternate temperature scale.
    public let allowScaleOverride: Bool
    /// Coldest pixel in the most recent temperature summary, if available.
    public let summaryColdest: Point?
    /// Hottest pixel in the most recent temperature summary, if available.
    public let summaryHottest: Point?
    /// Wall-clock time of the most recent summary, independent of the image timestamp.
    public let summaryUpdatedAt: Date?

    /// Returns true for summaries less than three seconds old, allowing up to one second of clock
    /// skew into the future.
    public func summaryIsFresh(at date: Date) -> Bool {
        guard let summaryUpdatedAt else { return false }
        let age = date.timeIntervalSince(summaryUpdatedAt)
        return age >= -1 && age < 3
    }

    /// Source image width in pixels.
    public var width: Int { image.width }

    /// Source image height in pixels.
    public var height: Int { image.height }

    @_spi(Bridge) public init(_ frame: WDThermalFrame, bytes: UnsafePointer<UInt8>?, count: Int) throws {
        let width = Int(frame.width), height = Int(frame.height)
        guard width > 0, height > 0, width <= 4096, height <= 4096, width * height <= 4_000_000,
              frame.has_temperature == 0 || (frame.kelvin_per_count.isFinite && frame.kelvin_per_count > 0 && frame.kelvin_offset.isFinite &&
                  (65535 * frame.kelvin_per_count + frame.kelvin_offset).isFinite),
              frame.summary_updated_ns == 0 || (frame.summary_cold_celsius.isFinite && frame.summary_hot_celsius.isFinite &&
                  frame.summary_cold_celsius <= frame.summary_hot_celsius &&
                  frame.summary_cold_x < frame.width && frame.summary_hot_x < frame.width &&
                  frame.summary_cold_y < frame.height && frame.summary_hot_y < frame.height),
              count == width * height * 4, let bytes,
              frame.cold_x < frame.width, frame.hot_x < frame.width,
              frame.cold_y < frame.height, frame.hot_y < frame.height,
              frame.cold_raw <= frame.hot_raw,
              let provider = CGDataProvider(data: Data(bytes: bytes, count: count) as CFData),
              let image = CGImage(width: width, height: height, bitsPerComponent: 8, bitsPerPixel: 32,
                                  bytesPerRow: width * 4, space: CGColorSpaceCreateDeviceRGB(),
                                  bitmapInfo: CGBitmapInfo(rawValue: CGImageAlphaInfo.last.rawValue),
                                  provider: provider, decode: nil, shouldInterpolate: false, intent: .defaultIntent) else {
            throw WendyError(message: "The camera sent an invalid thermal frame.")
        }
        self.image = image
        coldest = Point(x: Int(frame.cold_x), y: Int(frame.cold_y), raw: frame.cold_raw)
        hottest = Point(x: Int(frame.hot_x), y: Int(frame.hot_y), raw: frame.hot_raw)
        timestampNanoseconds = frame.timestamp_ns
        kelvinPerCount = frame.has_temperature != 0 ? frame.kelvin_per_count : nil
        kelvinOffset = frame.kelvin_offset
        allowScaleOverride = frame.allow_scale_override != 0
        summaryUpdatedAt = frame.summary_updated_ns == 0 ? nil : Date(timeIntervalSince1970: Double(frame.summary_updated_ns) / 1_000_000_000)
        summaryColdest = frame.summary_updated_ns == 0 ? nil : Point(x: Int(frame.summary_cold_x), y: Int(frame.summary_cold_y), raw: 0, celsius: frame.summary_cold_celsius)
        summaryHottest = frame.summary_updated_ns == 0 ? nil : Point(x: Int(frame.summary_hot_x), y: Int(frame.summary_hot_y), raw: 0, celsius: frame.summary_hot_celsius)
    }

}
