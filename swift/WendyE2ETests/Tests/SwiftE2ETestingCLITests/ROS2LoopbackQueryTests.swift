import Testing

@testable import SwiftE2ETestingCLI

struct ROS2LoopbackQueryTests {
    @Test func checksThePinnedQueryLayoutAndSysfsName() throws {
        let label = "ROS 2 /p123456789abc/image_raw"
        var response = try ROS2LoopbackQuery.request(number: 128)
        #expect(response.count == 72)
        #expect(response.enumerated().filter { $0.element != 0 }.map(\.offset) == [0, 60])
        #expect(response[0] == 128 && response[60] == 8)
        response.replaceSubrange(8..<(8 + label.utf8.count), with: label.utf8)
        try ROS2LoopbackQuery.check(response, number: 128, label: label, sysfsLabel: label)
        for offset in [0, 1, 8, 68, 71] {
            var changed = response
            changed[offset] ^= 1
            #expect(throws: ROS2LoopbackQuery.Failure.self) {
                try ROS2LoopbackQuery.check(changed, number: 128, label: label, sysfsLabel: label)
            }
        }
        #expect(throws: ROS2LoopbackQuery.Failure.self) {
            try ROS2LoopbackQuery.check(response, number: 128, label: label, sysfsLabel: "foreign")
        }
        #expect(throws: ROS2LoopbackQuery.Failure.self) {
            try ROS2LoopbackQuery.check(
                Array(response.dropLast()),
                number: 128,
                label: label,
                sysfsLabel: label
            )
        }
        for number in [127, 200] {
            #expect(throws: ROS2LoopbackQuery.Failure.self) {
                try ROS2LoopbackQuery.request(number: number)
            }
        }
    }
}
