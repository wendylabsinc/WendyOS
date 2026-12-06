import Foundation

struct ROS2Exposure: Equatable {
    static let size = 320 * 240
    let phase: Int
    let sequence: Int

    init(_ frame: Data) throws {
        guard frame.count == Self.size else {
            throw V4L2Frame.InvalidFrame("Incomplete ROS camera grayscale plane")
        }
        var word = 0
        for row in 0..<4 {
            for column in 0..<5 {
                let center = frame.startIndex + (60 * row + 30) * 320 + 64 * column + 32
                let samples = frame[(center - 4)...(center + 4)]
                let light = samples.allSatisfy { $0 > 165 }
                guard light || samples.allSatisfy({ $0 < 85 }) else {
                    throw V4L2Frame.InvalidFrame("Ambiguous ROS camera exposure tile")
                }
                word = (word << 1) | (light ? 1 : 0)
            }
        }
        phase = (word >> 16) & 3
        sequence = word & 65535
        guard word >> 18 == 2, phase < 3, sequence > 0 else {
            throw V4L2Frame.InvalidFrame("Invalid ROS camera exposure marker")
        }
    }
}
