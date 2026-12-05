import Foundation

/// The 72-byte v4l2loopback_config ABI of the fixture's pinned 0.15.4 driver.
enum ROS2LoopbackQuery {
    enum Failure: Error { case invalidNumber, unexpectedConfiguration }

    static func request(number: Int) throws -> [UInt8] {
        guard (128...199).contains(number) else { throw Failure.invalidNumber }
        var bytes = [UInt8](repeating: 0, count: 72)
        bytes[0] = UInt8(number)  // little-endian output_nr
        bytes[60] = 8  // max_openers in the original fixture request
        return bytes
    }

    static func check(_ bytes: [UInt8], number: Int, label: String, sysfsLabel: String) throws {
        guard (128...199).contains(number), bytes.count == 72,
            bytes.prefix(4).elementsEqual([UInt8(number), 0, 0, 0]),
            bytes[8..<40].prefix(while: { $0 != 0 }).elementsEqual(label.utf8),
            bytes[68..<72].allSatisfy({ $0 == 0 }), sysfsLabel == label
        else { throw Failure.unexpectedConfiguration }
    }
}
