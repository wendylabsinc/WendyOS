import Foundation

enum ALSAPCM {
    struct Invalid: Error, CustomStringConvertible {
        let description: String
        init(_ text: String) { description = text }
    }

    /// Disjoint, nonzero sample ranges distinguish a reopened input from stale playback.
    static func period(positive: Bool) -> Data {
        var seen = Set<Int16>()
        var bytes = Data()
        while seen.count < 64 {
            let value = Int16.random(in: 1...29999)
            guard seen.insert(value).inserted else { continue }
            var sample = (positive ? value : -value).littleEndian
            withUnsafeBytes(of: &sample) { bytes.append(contentsOf: $0) }
        }
        return bytes
    }

    static func count(_ data: Data, period: Data) throws -> Int {
        guard period.count == 128, data.count.isMultiple(of: 2) else {
            throw Invalid("Incomplete PCM period or s16le sample")
        }
        let bytes = [UInt8](data)
        let pattern = [UInt8](period)
        var start = 0
        while start < bytes.count && bytes[start] == 0 && bytes[start + 1] == 0 { start += 2 }
        guard start <= 32000 && bytes.count - start >= 8192 else {
            throw Invalid("Insufficient signal or excessive startup silence")
        }
        let prefix = bytes[start..<(start + pattern.count)]
        let twice = pattern + pattern
        guard
            let offset = stride(from: 0, to: pattern.count, by: 2).first(where: {
                twice[$0..<($0 + pattern.count)].elementsEqual(prefix)
            })
        else { throw Invalid("Unknown PCM period or byte alignment") }
        for i in start..<bytes.count where bytes[i] != pattern[(offset + i - start) % pattern.count]
        {
            throw Invalid("PCM differs from playback at byte \(i)")
        }
        return (bytes.count - start) / 2
    }
}
