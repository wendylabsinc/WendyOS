import Foundation
import Testing

struct ApplicationRecordingVerifierTests {
    @Test func rejectsTruncatedAndOverflowingWireValues() throws {
        for bytes: [UInt8] in [
            [0], [8, 128], [10, 4, 97], [9, 0], [13, 0],
            [8] + Array(repeating: 255, count: 9) + [2],
        ] {
            #expect(throws: RecordingVerificationError.self) { try RecordingWire(Data(bytes)) }
        }
        #expect(ApplicationRecordingVerifier.crc32c(Data("123456789".utf8)) == 0xe306_9283)
    }

    @Test func comparesSenderFieldsIndependentOfWireOrder() throws {
        let expected = try RecordingWire(Data([10, 1, 120, 58, 4, 24, 3, 40, 8]))
        let reordered = try RecordingWire(Data([58, 4, 40, 8, 24, 3, 10, 1, 120]))
        #expect(try expected.matchesRecord(reordered))
        let changed = try RecordingWire(Data([58, 4, 40, 9, 24, 3, 10, 1, 120]))
        #expect(try !expected.matchesRecord(changed))
    }
}
