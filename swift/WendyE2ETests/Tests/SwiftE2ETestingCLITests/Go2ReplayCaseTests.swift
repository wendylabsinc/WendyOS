import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2ReplayCaseTests {
    @Test
    func `kernel replay command uses the single Swift-owned process boundary`() {
        let repository = URL(fileURLWithPath: "/repo", isDirectory: true)
        let output = URL(fileURLWithPath: "/tmp/replay output", isDirectory: true)
        let arguments = Go2ReplayCaseCommand.kernelArguments(
            repository: repository,
            output: output,
            caseName: "normal",
            cameraLabel: "ci-go2-abcdef012345",
            admissionEnvironment: ["env", "PATH=/bin", "WENDY_SWIFT_E2E_TESTING_BIN=/cli"],
            hostPIDNamespace: "pid:[4026531836]"
        )

        #expect(
            arguments == [
                "sudo", "-n", "env", "PATH=/bin", "WENDY_SWIFT_E2E_TESTING_BIN=/cli",
                "WENDY_GO2_CAMERA_LABEL=ci-go2-abcdef012345",
                "unshare", "--mount", "--pid", "--fork", "--kill-child=KILL", "--mount-proc",
                "bash", "/repo/.github/scripts/run-go2-recorded-kernel.sh",
                "/tmp/replay output/normal.test", "/tmp/replay output/capture.test",
                "pid:[4026531836]",
            ]
        )
        #expect(!arguments.contains("python3"))
        #expect(!arguments.contains(where: { $0.hasSuffix("run-owned-media-test.py") }))
    }

    @Test
    func `checks admission runs the kernel drains the label and verifies the result in order`()
        async throws
    {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let recorder = Recorder()

        let receipt = try await Go2ReplayCaseWorkflow.run(
            input: fixture.input(),
            operations: fixture.operations(recorder: recorder)
        )

        #expect(receipt.caseName == "normal")
        #expect(receipt.cleanup == "owned namespace drained and exact-label node removed")
        #expect(await recorder.commands.map(\.timeout) == [30, 30, 180, 120])
        #expect(await recorder.commands.count == 4)
        #expect(await recorder.cameraChecks == 1)
        #expect(await recorder.preparedChecks == 2)
        #expect(await recorder.verifiedResults.count == 1)
        #expect(await recorder.verifiedResults.first?.0 == 0)
        #expect(await recorder.verifiedResults.first?.1 == "kernel log")
        let states = await recorder.states
        #expect(
            states.map(\.ownedLabel) == [
                nil, "ci-go2-abcdef012345", "ci-go2-abcdef012345", nil, nil,
            ]
        )
        #expect(states.map(\.namespaceDrained) == [true, false, true, true, true])
        #expect(states.map(\.passed) == [false, false, false, false, true])
    }

    @Test
    func `refuses occupied camera before checkout commands or ownership state`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let recorder = Recorder(cameraOccupied: true)

        await #expect(throws: (any Error).self) {
            try await Go2ReplayCaseWorkflow.run(
                input: fixture.input(),
                operations: fixture.operations(recorder: recorder)
            )
        }

        #expect(await recorder.commands.isEmpty)
        #expect(await recorder.states.count == 1)
        #expect(await recorder.states.first?.ownedLabel == nil)
        #expect(await recorder.preparedChecks == 0)
    }

    @Test
    func `refuses a dirty or unexpected checkout before creating the owned label`() async throws {
        for mismatch in [Recorder.Checkout.dirty, .wrongCommit] {
            let fixture = try Fixture()
            defer { fixture.remove() }
            let recorder = Recorder(checkout: mismatch)

            await #expect(throws: (any Error).self) {
                try await Go2ReplayCaseWorkflow.run(
                    input: fixture.input(),
                    operations: fixture.operations(recorder: recorder)
                )
            }

            #expect(await recorder.commands.count == 2)
            #expect(await recorder.states.count == 1)
            #expect(await recorder.states.first?.ownedLabel == nil)
            #expect(await recorder.cameraChecks == 1)
            #expect(await recorder.preparedChecks == 1)
        }
    }

    @Test
    func `retains the exact label when kernel namespace drain is uncertain`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let recorder = Recorder(kernelStatus: 124)

        await #expect(
            throws: Go2ReplayCaseWorkflow.Failure.namespaceDrainUncertain(
                "ci-go2-abcdef012345"
            )
        ) {
            try await Go2ReplayCaseWorkflow.run(
                input: fixture.input(),
                operations: fixture.operations(recorder: recorder)
            )
        }

        #expect(await recorder.commands.count == 3)
        #expect(await recorder.commands.last?.arguments.contains("go2-camera-cleanup") == false)
        #expect(await recorder.states.last?.ownedLabel == "ci-go2-abcdef012345")
        #expect(await recorder.states.last?.namespaceDrained == false)
        #expect(await recorder.states.last?.cleanup.contains("uncertain") == true)
    }

    @Test
    func `retains ownership receipt when exact-label cleanup fails`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let recorder = Recorder(cleanupStatus: 9)

        await #expect(throws: (any Error).self) {
            try await Go2ReplayCaseWorkflow.run(
                input: fixture.input(),
                operations: fixture.operations(recorder: recorder)
            )
        }

        #expect(await recorder.commands.count == 4)
        #expect(await recorder.states.last?.ownedLabel == "ci-go2-abcdef012345")
        #expect(await recorder.states.last?.namespaceDrained == true)
        #expect(
            await recorder.states.last?.cleanup
                == "owned namespace drained; exact-label cleanup pending"
        )
        #expect(await recorder.verifiedResults.isEmpty)
    }

    @Test
    func `cleans an expected-failure replay before applying its result assertion`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let recorder = Recorder(kernelStatus: 1)

        let receipt = try await Go2ReplayCaseWorkflow.run(
            input: fixture.input(expectedError: "bad H264"),
            operations: fixture.operations(recorder: recorder)
        )

        #expect(receipt.cleanup == "owned namespace drained and exact-label node removed")
        #expect(await recorder.commands.count == 4)
        #expect(await recorder.commands.last?.arguments.contains("go2-camera-cleanup") == true)
        #expect(await recorder.verifiedResults.first?.0 == 1)
        #expect(await recorder.states.last?.passed == true)
        #expect(await recorder.states.last?.ownedLabel == nil)
    }

    @Test
    func `releases the label before reporting a replay assertion failure`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let recorder = Recorder(resultFailure: true)

        await #expect(throws: (any Error).self) {
            try await Go2ReplayCaseWorkflow.run(
                input: fixture.input(),
                operations: fixture.operations(recorder: recorder)
            )
        }

        #expect(await recorder.commands.count == 4)
        #expect(await recorder.states.last?.ownedLabel == nil)
        #expect(await recorder.states.last?.namespaceDrained == true)
        #expect(await recorder.states.last?.passed == false)
    }

    @Test
    func `rejects invalid case identity before touching the host`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let input = fixture.input(cameraLabel: "unrelated-label")
        let recorder = Recorder()

        await #expect(throws: (any Error).self) {
            try await Go2ReplayCaseWorkflow.run(
                input: input,
                operations: fixture.operations(recorder: recorder)
            )
        }

        #expect(await recorder.cameraChecks == 0)
        #expect(await recorder.commands.isEmpty)
        #expect(await recorder.states.isEmpty)
    }

    @Test
    func `refuses a linked output directory before writing recovery state`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let realOutput = fixture.root.appendingPathComponent("real-output", isDirectory: true)
        try FileManager.default.createDirectory(at: realOutput, withIntermediateDirectories: false)
        try FileManager.default.removeItem(at: fixture.output)
        try FileManager.default.createSymbolicLink(
            at: fixture.output,
            withDestinationURL: realOutput
        )
        let recorder = Recorder()

        await #expect(throws: (any Error).self) {
            try await Go2ReplayCaseWorkflow.run(
                input: fixture.input(),
                operations: fixture.operations(recorder: recorder)
            )
        }

        #expect(await recorder.cameraChecks == 0)
        #expect(await recorder.commands.isEmpty)
        #expect(await recorder.states.isEmpty)
        #expect(try FileManager.default.contentsOfDirectory(atPath: realOutput.path).isEmpty)
    }

    private actor Recorder {
        struct Command: Sendable {
            let arguments: [String]
            let timeout: Int
            let log: URL
        }

        enum Checkout: Equatable {
            case clean
            case dirty
            case wrongCommit
        }

        private(set) var commands: [Command] = []
        private(set) var states: [Go2ReplayCaseWorkflow.State] = []
        private(set) var cameraChecks = 0
        private(set) var preparedChecks = 0
        private(set) var verifiedResults: [(Int32, String)] = []
        private let cameraOccupied: Bool
        private let checkout: Checkout
        private let kernelStatus: Int32
        private let cleanupStatus: Int32
        private let resultFailure: Bool

        init(
            cameraOccupied: Bool = false,
            checkout: Checkout = .clean,
            kernelStatus: Int32 = 0,
            cleanupStatus: Int32 = 0,
            resultFailure: Bool = false
        ) {
            self.cameraOccupied = cameraOccupied
            self.checkout = checkout
            self.kernelStatus = kernelStatus
            self.cleanupStatus = cleanupStatus
            self.resultFailure = resultFailure
        }

        func checkCamera() throws {
            cameraChecks += 1
            if cameraOccupied {
                throw Go2ReplayHostPreflight.Failure.refused("camera occupied")
            }
        }

        func verifyPrepared() {
            preparedChecks += 1
        }

        func execute(_ arguments: [String], timeout: Int, log: URL) throws -> Int32 {
            commands.append(Command(arguments: arguments, timeout: timeout, log: log))
            let output: String
            if arguments.starts(with: ["git", "status"]) {
                output = checkout == .dirty ? " M changed.go\n" : ""
            } else if arguments.starts(with: ["git", "rev-parse"]) {
                output =
                    checkout == .wrongCommit
                    ? "\(String(repeating: "b", count: 40))\n"
                    : "\(String(repeating: "a", count: 40))\n"
            } else if arguments.contains("run-go2-recorded-kernel.sh") {
                output = "kernel log"
                try Data(output.utf8).write(to: log)
                return kernelStatus
            } else if arguments.contains("go2-camera-cleanup") {
                output = "cleanup log"
                try Data(output.utf8).write(to: log)
                return cleanupStatus
            } else {
                output = "command log"
            }
            try Data(output.utf8).write(to: log)
            return 0
        }

        func record(_ state: Go2ReplayCaseWorkflow.State) {
            states.append(state)
        }

        func verifyResult(_ status: Int32, _ log: URL) throws {
            let text = try String(contentsOf: log, encoding: .utf8)
            verifiedResults.append((status, text))
            if resultFailure {
                throw Go2ReplayResult.Failure.invalid("replay assertion failed")
            }
        }
    }

    private struct Fixture: Sendable {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("go2-replay-case-\(UUID().uuidString)", isDirectory: true)
        var repository: URL { root.appendingPathComponent("repository", isDirectory: true) }
        var output: URL { root.appendingPathComponent("output", isDirectory: true) }

        func input(
            cameraLabel: String = "ci-go2-abcdef012345",
            expectedError: String? = nil
        ) -> Go2ReplayCaseWorkflow.Input {
            Go2ReplayCaseWorkflow.Input(
                caseName: "normal",
                cameraLabel: cameraLabel,
                repository: repository,
                output: output,
                replaySourceCommit: String(repeating: "a", count: 40),
                manifestSHA256: String(repeating: "c", count: 64),
                expectedError: expectedError,
                kernelArguments: ["sudo", "bash", "run-go2-recorded-kernel.sh"],
                cleanupArguments: ["sudo", "swift-e2e-testing", "go2-camera-cleanup"]
            )
        }

        init() throws {
            try FileManager.default.createDirectory(
                at: repository,
                withIntermediateDirectories: true
            )
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
        }

        func operations(recorder: Recorder) -> Go2ReplayCaseWorkflow.Operations {
            Go2ReplayCaseWorkflow.Operations(
                checkCamera: { try await recorder.checkCamera() },
                verifyPrepared: { await recorder.verifyPrepared() },
                runCommand: { arguments, timeout, log in
                    try await recorder.execute(arguments, timeout: timeout, log: log)
                },
                readLog: { try String(contentsOf: $0, encoding: .utf8) },
                writeState: { state in
                    await recorder.record(state)
                },
                verifyResult: { status, log in
                    try await recorder.verifyResult(status, log)
                }
            )
        }

        func remove() {
            try? FileManager.default.removeItem(at: root)
        }
    }
}
