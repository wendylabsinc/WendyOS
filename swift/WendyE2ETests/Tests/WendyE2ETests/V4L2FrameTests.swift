import Foundation
import Testing

struct V4L2FrameTests {
    @Test
    func allEightRawAndDecodedPatternsKeepTheirPhaseAndToggle() throws {
        for phase in 0..<4 {
            for toggle in 0..<2 {
                let raw = V4L2Frame.rawPattern(phase, toggle)
                let match = try V4L2Frame.match(raw, format: .yuyv)
                #expect(match.phase == phase && match.toggle == toggle)
                let lumas = V4L2Frame.lumas(phase, toggle)
                let line = lumas.flatMap { [UInt8](repeating: UInt8($0), count: 80) }
                var decoded = Data(Array(repeating: line, count: 240).flatMap { $0 })
                decoded.append(Data(repeating: 128, count: 38400))
                let result = try V4L2Frame.match(decoded, format: .i420)
                #expect(result.phase == phase && result.toggle == toggle)
                #expect(result.means == lumas.map(Double.init))
            }
        }
    }

    @Test
    func rejectsRawChromaCorruptionAndInvalidDecodedLumas() throws {
        var raw = V4L2Frame.rawPattern(0, 0)
        raw[1] ^= 1
        #expect(throws: V4L2Frame.InvalidFrame.self) { try V4L2Frame.match(raw, format: .yuyv) }
        #expect(throws: V4L2Frame.InvalidFrame.self) {
            try V4L2Frame.match(Data(raw.dropLast()), format: .i420)
        }
        let line = V4L2Frame.lumas(0, 0).flatMap { [UInt8](repeating: UInt8($0), count: 80) }
        var invalid = Data(Array(repeating: line, count: 240).flatMap { $0 })
        invalid.append(Data(repeating: 128, count: 38400))
        invalid[16 * 320 + 16] += 21
        #expect(throws: V4L2Frame.InvalidFrame.self) { try V4L2Frame.match(invalid, format: .i420) }
        for y in 16..<224 {
            for x in 16..<64 { invalid[y * 320 + x] = 41 }
        }
        #expect(throws: V4L2Frame.InvalidFrame.self) { try V4L2Frame.match(invalid, format: .i420) }
    }
}
