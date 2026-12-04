import Foundation

enum V4L2Frame {
    static let bars = [
        [32, 64, 128, 216], [32, 128, 216, 64], [64, 216, 32, 128], [216, 64, 128, 32],
    ]
    static func lumas(_ phase: Int, _ toggle: Int) -> [Int] {
        bars[phase].map { toggle == 0 ? $0 : 248 - $0 }
    }
    static func rawPattern(_ phase: Int, _ toggle: Int) -> Data {
        let line = lumas(phase, toggle).flatMap { y in
            Array(repeating: [UInt8(y), UInt8(128)], count: 80).flatMap { $0 }
        }
        return Data(Array(repeating: line, count: 240).flatMap { $0 })
    }
}

extension V4L2Frame {
    enum Format { case yuyv, i420 }

    struct Match {
        let phase, toggle: Int
        let means: [Double]
    }

    static let patterns = (0..<4).map { phase in (0..<2).map { rawPattern(phase, $0) } }

    static func match(_ frame: Data, format: Format) throws -> Match {
        switch format {
        case .yuyv:
            guard let phase = patterns.firstIndex(where: { $0.contains(frame) }),
                let toggle = patterns[phase].firstIndex(of: frame)
            else { throw InvalidFrame("Raw bytes differ from the eight 320x240 YUYV inputs") }
            return Match(phase: phase, toggle: toggle, means: [])
        case .i420:
            guard frame.count == 320 * 240 * 3 / 2 else {
                throw InvalidFrame("Incomplete I420 frame")
            }
            // Inspect the same 48 × 208 interior of every bar as the source oracle.
            let stats = frame.withUnsafeBytes { (bytes: UnsafeRawBufferPointer) in
                (0..<4).map { bar in
                    var sum = 0
                    var low = 255
                    var high = 0
                    for y in 16..<224 {
                        let start = y * 320 + bar * 80 + 16
                        for i in start..<(start + 48) {
                            let value = Int(bytes[i])
                            low = min(low, value)
                            high = max(high, value)
                            sum += value
                        }
                    }
                    return (Double(sum) / (48 * 208), low, high)
                }
            }
            for phase in 0..<4 {
                for toggle in 0..<2 {
                    let targets = lumas(phase, toggle)
                    if zip(stats, targets).allSatisfy({ sample, target in
                        abs(sample.0 - Double(target)) <= 8 && sample.1 >= target - 20
                            && sample.2 <= target + 20
                    }) {
                        return Match(
                            phase: phase,
                            toggle: toggle,
                            means: stats.map { ($0.0 * 100).rounded(.toNearestOrEven) / 100 }
                        )
                    }
                }
            }
            throw InvalidFrame("Decoded I420 lumas differ from the eight input patterns")
        }
    }

    struct InvalidFrame: Error, CustomStringConvertible {
        let description: String
        init(_ description: String) { self.description = description }
    }
}
