package import Foundation

package enum WendyV4L2Pattern {
    private static let bars = [
        [32, 64, 128, 216], [32, 128, 216, 64], [64, 216, 32, 128], [216, 64, 128, 32],
    ]
    package static func lumas(_ phase: Int, _ toggle: Int) -> [Int] {
        bars[phase].map { toggle == 0 ? $0 : 248 - $0 }
    }
    package static func rawPattern(_ phase: Int, _ toggle: Int) -> Data {
        let line = lumas(phase, toggle).flatMap { y in
            Array(repeating: [UInt8(y), UInt8(128)], count: 80).flatMap { $0 }
        }
        return Data(Array(repeating: line, count: 240).flatMap { $0 })
    }
}
