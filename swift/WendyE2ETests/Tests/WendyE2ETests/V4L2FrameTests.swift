import Foundation
import Testing
#if canImport(Crypto)
    import Crypto
#endif

struct V4L2FrameTests {
    #if canImport(Crypto)
        @Test func generatedFramesMatchIndependentYUYVHashes() {
            let expected = [
                ["2932006bbed96e3f32241fae636de5556edf81960b23a2cccbcc78ddc8fb1d2c", "b95a85d5b98b535896bd50a4f994d4f699a78f6e0a9f148ba706a66b550a5f8f"],
                ["81751dfa324cdd48a4f17faa5d95ca459d529735e0d6880be81f228ef53388f4", "5d683a0918b7d95cb8c6aa6c69a6e054e8251239f349b80159d7107d6364a4d7"],
                ["ef85aac5c210775a48b514eeda1e0167fee201b7131bdc91ea6b6b6ea641a671", "400c2fa850861967f8470d1b68d8a33ece414f29408c1111b146db44f78bfa52"],
                ["436f8e38a1561d719d10e7ed56aadccbeb598e688647eac27d6a8e77804db671", "dbae95725819e2a152fa565248435dd05a25c317c665e46f227c8cf2b77d7391"],
            ]
            for phase in 0..<4 {
                for toggle in 0..<2 {
                    let bytes = V4L2Frame.rawPattern(phase, toggle)
                    #expect(bytes.count == 153600)
                    let digest = SHA256.hash(data: bytes).map { String(format: "%02x", $0) }.joined()
                    #expect(digest == expected[phase][toggle])
                }
            }
        }
    #endif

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
