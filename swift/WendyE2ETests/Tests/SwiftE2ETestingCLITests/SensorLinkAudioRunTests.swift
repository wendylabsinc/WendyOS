import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct SensorLinkAudioRunTests {
    private let testName = "TestSensorLinkMicrophonesRecordKernelLoopbackWithLivePipeWire"

    @Test
    func `requires an exact normal pass without skip or failure`() {
        let pass = "--- PASS: \(testName) (0.01s)\n"
        #expect(SensorLinkAudioRun.normalPass(status: 0, log: pass, testName: testName))
        #expect(!SensorLinkAudioRun.normalPass(status: 1, log: pass, testName: testName))
        #expect(
            !SensorLinkAudioRun.normalPass(
                status: 0,
                log: "--- PASS: other (0.01s)\n",
                testName: testName
            )
        )
        #expect(
            !SensorLinkAudioRun.normalPass(
                status: 0,
                log: "--- PASS: \(testName) (0.01s)\n--- SKIP: other\n",
                testName: testName
            )
        )
        #expect(
            !SensorLinkAudioRun.normalPass(
                status: 0,
                log: "--- PASS: \(testName) (0.01s)\n--- FAIL: other\n",
                testName: testName
            )
        )
    }

    @Test
    func `accepts only an expected mutation failure`() {
        let message = "kernel recording crossed microphone identities"
        let failure = "--- FAIL: \(testName) (0.01s)\n\(message)\n"
        #expect(
            SensorLinkAudioRun.expectedFailure(
                status: 1,
                log: failure,
                testName: testName,
                diagnostics: [
                    "crossed microphone identities", "did not preserve exact microphone PCM",
                ]
            )
        )
        #expect(
            !SensorLinkAudioRun.expectedFailure(
                status: 0,
                log: failure,
                testName: testName,
                diagnostics: ["crossed microphone identities"]
            )
        )
        #expect(
            !SensorLinkAudioRun.expectedFailure(
                status: 1,
                log: "--- SKIP: \(testName)\n\(message)\n",
                testName: testName,
                diagnostics: ["crossed microphone identities"]
            )
        )
        #expect(
            !SensorLinkAudioRun.expectedFailure(
                status: 1,
                log: "--- FAIL: \(testName) (0.01s)\nunrelated error\n",
                testName: testName,
                diagnostics: ["crossed microphone identities"]
            )
        )
    }

    @Test
    func `runs exactly one named Go test with the fixture flags`() {
        #expect(
            SensorLinkAudioRun.testArguments(testName: testName)
                == [
                    "-test.run", "^\(testName)$", "-test.v", "-test.count=1",
                    "-test.timeout=0",
                ]
        )
    }

    @Test
    func `requires nonempty diagnostics only for mutation controls`() {
        #expect(SensorLinkAudioRun.validExpectedDiagnostics(expectFailure: false, diagnostics: []))
        #expect(
            !SensorLinkAudioRun.validExpectedDiagnostics(
                expectFailure: false,
                diagnostics: ["expected"]
            )
        )
        #expect(!SensorLinkAudioRun.validExpectedDiagnostics(expectFailure: true, diagnostics: []))
        #expect(
            !SensorLinkAudioRun.validExpectedDiagnostics(expectFailure: true, diagnostics: [""])
        )
        #expect(
            SensorLinkAudioRun.validExpectedDiagnostics(
                expectFailure: true,
                diagnostics: ["expected"]
            )
        )
    }

    @Test
    func `accepts only simple Go test identifiers`() {
        #expect(SensorLinkAudioRun.isValidTestName(testName))
        #expect(!SensorLinkAudioRun.isValidTestName("Test short"))
        #expect(!SensorLinkAudioRun.isValidTestName("Test/Other"))
        #expect(!SensorLinkAudioRun.isValidTestName("testLowercase"))
    }
}
