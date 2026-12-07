import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2ReplayCaseCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-replay-case",
        abstract: "Run one admitted Go2 replay case and verify its result.",
        shouldDisplay: false
    )

    @Option(name: .long) var repository: String
    @Option(name: .long) var prepared: String
    @Option(name: .long) var output: String
    @Option(name: .long) var caseName: String
    @Option(name: .long) var replaySourceCommit: String
    @Option(name: .long) var manifestSHA256: String
    @Option(name: .long) var confirmedRobotSerial: String
    @Option(name: .long) var cameraLabel: String
    @Option(name: .long) var expectedError: String?

    mutating func run() async throws {
        let root = URL(fileURLWithPath: repository, isDirectory: true).standardizedFileURL
        let preparedRoot = URL(fileURLWithPath: prepared, isDirectory: true).standardizedFileURL
        let outputRoot = URL(fileURLWithPath: output, isDirectory: true).standardizedFileURL
        let environment = ProcessInfo.processInfo.environment
        let cli = URL(fileURLWithPath: CommandLine.arguments[0]).resolvingSymlinksInPath()
        let caseNameValue = caseName
        let manifestHashValue = manifestSHA256
        let serialValue = confirmedRobotSerial
        let expectedErrorValue = expectedError
        let admissionEnvironment = Self.admissionEnvironment(cli: cli, environment: environment)
        let hostPIDNamespace = try FileManager.default.destinationOfSymbolicLink(
            atPath: "/proc/self/ns/pid"
        )
        let kernelArguments = Self.kernelArguments(
            repository: root,
            output: outputRoot,
            caseName: caseName,
            cameraLabel: cameraLabel,
            admissionEnvironment: admissionEnvironment,
            hostPIDNamespace: hostPIDNamespace
        )
        let cleanupArguments =
            ["sudo", "-n"] + admissionEnvironment + [
                cli.path, "go2-camera-cleanup", "--label", cameraLabel,
            ]
        let stateURL = outputRoot.appendingPathComponent("case-state-\(caseName).json")

        let input = Go2ReplayCaseWorkflow.Input(
            caseName: caseName,
            cameraLabel: cameraLabel,
            repository: root,
            output: outputRoot,
            replaySourceCommit: replaySourceCommit,
            manifestSHA256: manifestSHA256,
            expectedError: expectedError,
            kernelArguments: kernelArguments,
            cleanupArguments: cleanupArguments
        )
        let operations = Go2ReplayCaseWorkflow.Operations(
            checkCamera: { try Self.checkCameraNode() },
            verifyPrepared: {
                _ = try Go2RecordingArchiveContract.verifyPreparedReplay(
                    archive: preparedRoot.appendingPathComponent("corpus", isDirectory: true),
                    plan: preparedRoot.appendingPathComponent("plan.json"),
                    provenance: preparedRoot.appendingPathComponent(
                        "provenance",
                        isDirectory: true
                    ),
                    replayManifest: preparedRoot.appendingPathComponent("replay.json"),
                    confirmedSerial: serialValue,
                    expectedManifestSHA256: manifestHashValue
                )
            },
            runCommand: { arguments, timeout, log in
                try await Go2OwnedCommand.execute(
                    command: arguments,
                    timeoutSeconds: timeout,
                    log: log
                )
            },
            readLog: { try String(contentsOf: $0, encoding: .utf8) },
            writeState: { state in
                let data = try Go2ReplayCaseWorkflow.encode(state)
                try data.write(to: stateURL, options: .atomic)
            },
            verifyResult: { status, log in
                try Go2ReplayResult.verify(
                    name: caseNameValue,
                    exitCode: status,
                    log: log,
                    manifestSHA256: manifestHashValue,
                    expectedError: expectedErrorValue
                )
            }
        )
        let receipt = try await Go2ReplayCaseWorkflow.run(input: input, operations: operations)
        print("Go2 replay case passed: \(receipt.caseName)")
    }

    private static func checkCameraNode() throws {
        var metadata = stat()
        if lstat("/dev/video128", &metadata) == 0 {
            try Go2ReplayHostPreflight.validateCameraNode(
                true,
                message: "reserved camera was occupied before replay"
            )
            return
        }
        guard errno == ENOENT else {
            throw Go2ReplayHostPreflight.Failure.systemCall(
                "inspect /dev/video128",
                errno
            )
        }
    }

    static func kernelArguments(
        repository: URL,
        output: URL,
        caseName: String,
        cameraLabel: String,
        admissionEnvironment: [String],
        hostPIDNamespace: String
    ) -> [String] {
        ["sudo", "-n"] + admissionEnvironment + [
            "WENDY_GO2_CAMERA_LABEL=\(cameraLabel)",
            "unshare", "--mount", "--pid", "--fork", "--kill-child=KILL", "--mount-proc",
            "bash",
            repository.appendingPathComponent(
                ".github/scripts/run-go2-recorded-kernel.sh"
            ).path,
            output.appendingPathComponent("\(caseName).test").path,
            output.appendingPathComponent("capture.test").path,
            hostPIDNamespace,
        ]
    }

    private static func admissionEnvironment(
        cli: URL,
        environment: [String: String]
    ) -> [String] {
        var arguments = [
            "env", "PATH=\(environment["PATH", default: ""])",
            "WENDY_SWIFT_E2E_TESTING_BIN=\(cli.path)",
        ]
        for key in [
            "GITHUB_ACTIONS", "RUNNER_ENVIRONMENT", "WENDY_GO2_VM_BOOT_ID",
            "WENDY_GO2_VM_PRODUCT_UUID", "WENDY_GO2_RECORDING",
        ] {
            arguments.append("\(key)=\(environment[key, default: ""])")
        }
        return arguments
    }
}

struct Go2ReplayCaseWorkflow {
    struct Input: Sendable {
        let caseName: String
        let cameraLabel: String
        let repository: URL
        let output: URL
        let replaySourceCommit: String
        let manifestSHA256: String
        let expectedError: String?
        let kernelArguments: [String]
        let cleanupArguments: [String]
    }

    struct State: Codable, Equatable, Sendable {
        let caseName: String
        var ownedLabel: String?
        var namespaceDrained: Bool
        var cleanup: String
        var passed: Bool
        var log: String?

        private enum CodingKeys: String, CodingKey {
            case caseName = "case_name"
            case ownedLabel = "owned_label"
            case namespaceDrained = "namespace_drained"
            case cleanup
            case passed
            case log
        }
    }

    struct Receipt: Equatable, Sendable {
        let caseName: String
        let log: URL
        let cleanup: String
    }

    enum Failure: Error, LocalizedError, Equatable {
        case invalid(String)
        case commandFailed(URL, Int32)
        case checkoutChanged
        case namespaceDrainUncertain(String)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .commandFailed(let log, let status):
                "command failed (\(status)); see \(log.path)"
            case .checkoutChanged:
                "reviewed checkout changed during replay"
            case .namespaceDrainUncertain(let label):
                "uncertain namespace drain; retained owned node \(label)"
            }
        }
    }

    struct Operations: Sendable {
        let checkCamera: @Sendable () async throws -> Void
        let verifyPrepared: @Sendable () async throws -> Void
        let runCommand: @Sendable ([String], Int, URL) async throws -> Int32
        let readLog: @Sendable (URL) async throws -> String
        let writeState: @Sendable (State) async throws -> Void
        let verifyResult: @Sendable (Int32, URL) async throws -> Void
    }

    static func run(input: Input, operations: Operations) async throws -> Receipt {
        guard
            input.caseName.range(
                of: #"^[a-z0-9][a-z0-9-]{0,63}$"#,
                options: .regularExpression
            ) != nil,
            input.cameraLabel.range(
                of: #"^ci-go2-[a-f0-9]{12}$"#,
                options: .regularExpression
            ) != nil,
            input.replaySourceCommit.range(
                of: #"^[a-f0-9]{40}$"#,
                options: .regularExpression
            ) != nil,
            input.manifestSHA256.range(
                of: #"^[a-f0-9]{64}$"#,
                options: .regularExpression
            ) != nil
        else {
            throw Failure.invalid("invalid replay case identity, source commit, or manifest hash")
        }
        try validatePrivateOutput(input.output)

        var state = State(
            caseName: input.caseName,
            ownedLabel: nil,
            namespaceDrained: true,
            cleanup: "case not started",
            passed: false,
            log: nil
        )
        try await operations.writeState(state)
        try await operations.checkCamera()
        try await operations.verifyPrepared()
        var commandNumber = 0
        func run(_ arguments: [String], timeout: Int) async throws -> (Int32, URL) {
            commandNumber += 1
            let log = input.output.appendingPathComponent(
                String(format: "case-%@-command-%02d.log", input.caseName, commandNumber)
            )
            let status = try await operations.runCommand(arguments, timeout, log)
            return (status, log)
        }

        let (statusCode, statusLog) = try await run(
            ["git", "status", "--porcelain", "--untracked-files=all"],
            timeout: 30
        )
        guard statusCode == 0 else { throw Failure.commandFailed(statusLog, statusCode) }
        let status = try await operations.readLog(statusLog)
        let (commitCode, commitLog) = try await run(["git", "rev-parse", "HEAD"], timeout: 30)
        guard commitCode == 0 else { throw Failure.commandFailed(commitLog, commitCode) }
        let commit = try await operations.readLog(commitLog).trimmingCharacters(
            in: .whitespacesAndNewlines
        )
        guard status.isEmpty, commit == input.replaySourceCommit else {
            throw Failure.checkoutChanged
        }

        state.ownedLabel = input.cameraLabel
        state.namespaceDrained = false
        state.cleanup = "namespace drain pending"
        try await operations.writeState(state)

        let (kernelStatus, kernelLog) = try await run(input.kernelArguments, timeout: 180)
        state.log = kernelLog.path
        guard kernelStatus < 124 else {
            state.cleanup = "namespace drain uncertain; retained owned node \(input.cameraLabel)"
            try await operations.writeState(state)
            throw Failure.namespaceDrainUncertain(input.cameraLabel)
        }

        state.namespaceDrained = true
        state.cleanup = "owned namespace drained; exact-label cleanup pending"
        try await operations.writeState(state)
        let (cleanupStatus, cleanupLog) = try await run(input.cleanupArguments, timeout: 120)
        guard cleanupStatus == 0 else {
            throw Failure.commandFailed(cleanupLog, cleanupStatus)
        }

        state.ownedLabel = nil
        state.cleanup = "owned namespace drained and exact-label node removed"
        try await operations.writeState(state)
        try await operations.verifyPrepared()
        try await operations.verifyResult(kernelStatus, kernelLog)
        state.passed = true
        try await operations.writeState(state)
        return Receipt(caseName: input.caseName, log: kernelLog, cleanup: state.cleanup)
    }

    static func encode(_ state: State) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        return try encoder.encode(state) + Data([0x0a])
    }

    private static func validatePrivateOutput(_ output: URL) throws {
        var metadata = stat()
        guard lstat(output.path, &metadata) == 0,
            (metadata.st_mode & S_IFMT) == S_IFDIR,
            (metadata.st_mode & 0o077) == 0
        else {
            throw Failure.invalid("replay output must be an existing private directory")
        }
    }
}
