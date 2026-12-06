import ArgumentParser
import Testing

@testable import SwiftE2ETestingCLI

struct V4L2FeedTests {
    @Test func onlyOrderedPhasesCompleteAndEachTransitionRestartsTheToggle() throws {
        var phases = V4L2FeedCommand.Phases()
        for phase in 0...3 {
            #expect(phases.phase == phase && phases.toggle == 0)
            phases.wroteFrame()
            #expect(phases.toggle == 1)
            for byte in Array("01234x".utf8)
            where phase == 3 || byte != UInt8(ascii: "1") + UInt8(phase) {
                #expect(throws: ValidationError.self) { try phases.advance(byte) }
                #expect(phases.phase == phase && phases.toggle == 1)
            }
            if phase < 3 {
                #expect(throws: ValidationError.self) { try phases.end() }
                try phases.advance(UInt8(ascii: "1") + UInt8(phase))
            } else {
                try phases.end()
            }
        }
    }
}
