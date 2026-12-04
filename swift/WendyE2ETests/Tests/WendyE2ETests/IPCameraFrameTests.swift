import Foundation
import Testing

struct IPCameraFrameTests {
    @Test func requiresTwoForwardChangesInCompleteFrames() throws {
        func frame(_ phase: Int, inverted: Bool = false) -> Data {
            let line = V4L2Frame.lumas(phase, inverted ? 1 : 0).flatMap {
                Array(repeating: UInt8($0), count: 80)
            }
            return Data(Array(repeating: line, count: 240).joined())
                + Data(repeating: 128, count: 320 * 240 / 2)
        }
        let a = frame(3)
        let b = frame(0)
        let c = frame(1)
        let actual = try IPCameraFrames(a + a + b + c)
        #expect(actual.count == 4 && actual.phases == [3, 0, 1])
        for bad in [
            Data(), a + a + a, a + b, a + c + b, a + b + c.dropLast(),
            a + b + frame(1, inverted: true),
        ] {
            #expect(throws: V4L2Frame.InvalidFrame.self) { try IPCameraFrames(bad) }
        }
    }
}
