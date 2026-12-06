import Foundation
import Testing

struct ALSAPCMTests {
    @Test func acceptsOnlyTheCurrentWholeSampleSequence() throws {
        let positive = ALSAPCM.period(positive: true)
        let negative = ALSAPCM.period(positive: false)
        let rotated = Data(positive.dropFirst(14) + positive.prefix(14))
        let signal = (0..<64).reduce(into: Data()) { data, _ in data.append(rotated) }
        #expect(
            try ALSAPCM.count(Data(repeating: 0, count: 32000) + signal, period: positive) == 4096
        )
        for wrong in [
            Data(), Data(repeating: 0, count: 40960), signal.dropLast(), Data(signal.dropLast(2)),
            Data(repeating: 0, count: 32002) + signal, Data(signal.dropFirst()) + signal.prefix(1),
            signal + Data("xx".utf8),
        ] {
            #expect(throws: ALSAPCM.Invalid.self) { try ALSAPCM.count(wrong, period: positive) }
        }
        #expect(throws: ALSAPCM.Invalid.self) { try ALSAPCM.count(signal, period: negative) }
    }
}
