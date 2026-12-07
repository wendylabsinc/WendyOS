import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2ReplayRecoveryCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-replay-recover",
        abstract: "Recover exact Go2 replay cleanup after supervisor interruption.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Prepared replay directory owning this run.")
    var prepared: String

    @Option(name: .long, help: "The run directory created for the replay.")
    var outputDirectory: String

    @Flag(help: "The Swift coordinator returned success.")
    var coordinatorSucceeded = false

    mutating func run() async throws {
        let preparedURL = URL(fileURLWithPath: prepared, isDirectory: true)
        let outputURL = URL(fileURLWithPath: outputDirectory, isDirectory: true)
        do {
            let result = try await Go2ReplayRecovery.execute(
                prepared: preparedURL,
                output: outputURL,
                coordinatorSucceeded: coordinatorSucceeded,
                cli: URL(fileURLWithPath: CommandLine.arguments[0]).resolvingSymlinksInPath()
            )
            if coordinatorSucceeded, !result.replayPassed {
                throw Go2ReplayRecovery.Failure.invalid(
                    "successful coordinator did not leave a complete replay receipt"
                )
            }
            print("Go2 replay recovery verified: \(result.cleanup)")
        } catch {
            try? Go2ReplayRecovery.recordFailure(
                prepared: preparedURL,
                output: outputURL,
                reason: error.localizedDescription
            )
            throw error
        }
    }
}

enum Go2ReplayRecovery {
    typealias Cleanup = @Sendable (String, URL) async throws -> Int32

    struct Result: Equatable {
        let replayPassed: Bool
        let cleanup: String
    }

    enum Decision: Equatable {
        case complete
        case clean(String)
        case retain(String)
    }

    enum Failure: Error, LocalizedError {
        case invalid(String)
        case commandFailed(Int32)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .commandFailed(let status): "exact-label cleanup command failed (\(status))"
            }
        }
    }

    static func execute(
        prepared: URL,
        output: URL,
        coordinatorSucceeded: Bool,
        cli: URL,
        runCleanup: Cleanup? = nil
    ) async throws -> Result {
        let outputRoot = try validatedOutput(prepared: prepared, output: output)

        let states = try readStates(in: outputRoot)
        let expected = try expectedCaseNames(in: outputRoot)
        let decision = decide(
            states: states,
            coordinatorSucceeded: coordinatorSucceeded,
            expectedCaseNames: expected
        )
        var replayPassed = coordinatorSucceeded
        var cleanup =
            coordinatorSucceeded
            ? (states.first?.cleanup ?? "replay completed")
            : "coordinator failed; no camera label remains owned"

        switch decision {
        case .complete:
            break
        case .retain(let reason):
            replayPassed = false
            cleanup = reason
        case .clean(let label):
            replayPassed = false
            cleanup = "owned namespace drained; exact-label recovery cleanup pending"
            try updateEvidence(at: outputRoot, replayPassed: false, cleanup: cleanup)
            let log = outputRoot.appendingPathComponent(
                "recovery-cleanup-\(UUID().uuidString.lowercased()).log"
            )
            let status: Int32
            if let runCleanup {
                status = try await runCleanup(label, log)
            } else {
                let environment = ProcessInfo.processInfo.environment
                let arguments =
                    admissionEnvironment(cli: cli, environment: environment) + [
                        cli.path, "go2-camera-cleanup", "--label", label,
                    ]
                status = try await Go2OwnedCommand.execute(
                    command: ["sudo", "-n"] + arguments,
                    timeoutSeconds: 120,
                    log: log
                )
            }
            guard status == 0 else { throw Failure.commandFailed(status) }
            cleanup =
                "owned namespace drained and exact-label node removed after supervisor recovery"
        }

        if case .retain = decision {
            try updateEvidence(
                at: outputRoot,
                replayPassed: false,
                cleanup: cleanup
            )
            throw Failure.invalid(cleanup)
        }

        try Go2RecordedReplayRun.removeTestBinaries(from: outputRoot)
        try updateEvidence(
            at: outputRoot,
            replayPassed: replayPassed,
            cleanup: cleanup
        )

        if coordinatorSucceeded, decision != .complete {
            replayPassed = false
        }
        return Result(replayPassed: replayPassed, cleanup: cleanup)
    }

    static func recordFailure(prepared: URL, output: URL, reason: String) throws {
        let outputRoot = try validatedOutput(prepared: prepared, output: output)
        try updateEvidence(
            at: outputRoot,
            replayPassed: false,
            cleanup: "recovery failed: \(reason)"
        )
    }

    private static func validatedOutput(prepared: URL, output: URL) throws -> URL {
        let preparedRoot = prepared.standardizedFileURL.resolvingSymlinksInPath()
        let outputRoot = output.standardizedFileURL
        let runName = outputRoot.lastPathComponent
        guard outputRoot.deletingLastPathComponent() == preparedRoot,
            runName.range(of: #"^run-[a-f0-9]{32}$"#, options: .regularExpression) != nil
        else {
            throw Failure.invalid("recovery output must be a run directory under prepared replay")
        }
        try Go2RecordedReplayRun.requirePrivateOutput(outputRoot)
        return outputRoot
    }

    static func decide(
        states: [Go2ReplayCaseWorkflow.State],
        coordinatorSucceeded: Bool,
        expectedCaseNames: [String]?
    ) -> Decision {
        let ownedLabels = Set(states.compactMap(\.ownedLabel))
        guard ownedLabels.count <= 1 else {
            return .retain("multiple camera labels are recorded; retained resources")
        }
        if let label = ownedLabels.first {
            guard label.range(of: #"^ci-go2-[a-f0-9]{12}$"#, options: .regularExpression) != nil
            else {
                return .retain("invalid ownership label; retained resources")
            }
            guard let state = states.first(where: { $0.ownedLabel == label }),
                state.namespaceDrained
            else {
                return .retain("namespace drain uncertain; retained owned node \(label)")
            }
            return .clean(label)
        }

        guard states.allSatisfy(\.namespaceDrained) else {
            return .retain("case state says a namespace may still be active; retained resources")
        }
        guard coordinatorSucceeded else { return .complete }
        guard let expectedCaseNames,
            !expectedCaseNames.isEmpty,
            Set(states.map(\.caseName)) == Set(expectedCaseNames),
            states.count == expectedCaseNames.count,
            states.allSatisfy(\.passed)
        else {
            return .retain("successful exit lacks passing receipts for every replay case")
        }
        return .complete
    }

    private static func readStates(in output: URL) throws -> [Go2ReplayCaseWorkflow.State] {
        let names = try FileManager.default.contentsOfDirectory(atPath: output.path)
            .filter { $0.hasPrefix("case-state-") && $0.hasSuffix(".json") }
            .sorted()
        return try names.map { name in
            let url = output.appendingPathComponent(name)
            let data = try readPrivateRegularFile(url)
            let state = try JSONDecoder().decode(Go2ReplayCaseWorkflow.State.self, from: data)
            guard name == "case-state-\(state.caseName).json" else {
                throw Failure.invalid("case state filename does not match its case name")
            }
            return state
        }
    }

    private static func expectedCaseNames(in output: URL) throws -> [String]? {
        let url = output.appendingPathComponent("build-inputs.log")
        guard existsWithoutFollowingLinks(url) else { return nil }
        let evidence = try JSONDecoder().decode(
            Go2ReplayBuildEvidence.self,
            from: readPrivateRegularFile(url)
        )
        return ["normal"] + evidence.mutations.map(\.name)
    }

    private static func readPrivateRegularFile(_ url: URL) throws -> Data {
        let descriptor = open(url.path, O_RDONLY | O_NOFOLLOW | O_NONBLOCK)
        guard descriptor >= 0 else {
            throw Failure.invalid("could not safely open recovery receipt \(url.lastPathComponent)")
        }
        defer { _ = close(descriptor) }
        var metadata = stat()
        #if os(Linux)
            let effectiveUID = Glibc.geteuid()
        #elseif os(macOS)
            let effectiveUID = Darwin.geteuid()
        #else
            let effectiveUID: uid_t = .max
        #endif
        guard fstat(descriptor, &metadata) == 0,
            (metadata.st_mode & S_IFMT) == S_IFREG,
            metadata.st_uid == effectiveUID,
            metadata.st_size >= 0,
            metadata.st_size <= 1_048_576
        else {
            throw Failure.invalid("recovery receipt is not a small owned regular file")
        }
        return try FileHandle(fileDescriptor: descriptor, closeOnDealloc: false).readToEnd()
            ?? Data()
    }

    private static func existsWithoutFollowingLinks(_ url: URL) -> Bool {
        var metadata = stat()
        if lstat(url.path, &metadata) == 0 { return true }
        return errno != ENOENT
    }

    private static func admissionEnvironment(
        cli: URL,
        environment: [String: String]
    ) -> [String] {
        var values = ["env", "PATH=\(environment["PATH", default: ""])"]
        for key in [
            "GITHUB_ACTIONS", "RUNNER_ENVIRONMENT", "WENDY_GO2_VM_BOOT_ID",
            "WENDY_GO2_VM_PRODUCT_UUID", "WENDY_GO2_RECORDING",
        ] {
            values.append("\(key)=\(environment[key, default: ""])")
        }
        values.append("WENDY_SWIFT_E2E_TESTING_BIN=\(cli.path)")
        return values
    }

    private static func updateEvidence(
        at output: URL,
        replayPassed: Bool,
        cleanup: String
    ) throws {
        let url = output.appendingPathComponent("evidence.json")
        var object = try JSONSerialization.jsonObject(with: readPrivateRegularFile(url))
        guard var dictionary = object as? [String: Any] else {
            throw Failure.invalid("replay evidence is not a JSON object")
        }
        dictionary["replay_passed"] = replayPassed
        dictionary["cleanup"] = cleanup
        object = dictionary
        var data = try JSONSerialization.data(
            withJSONObject: object,
            options: [.prettyPrinted, .sortedKeys]
        )
        data.append(0x0a)
        let temporary = output.appendingPathComponent(
            ".evidence-recovery-\(UUID().uuidString.lowercased()).json"
        )
        let descriptor = open(temporary.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o600)
        guard descriptor >= 0 else {
            throw Failure.invalid("could not create private recovery evidence")
        }
        do {
            try FileHandle(fileDescriptor: descriptor, closeOnDealloc: true).write(contentsOf: data)
        } catch {
            _ = unlink(temporary.path)
            throw error
        }
        guard rename(temporary.path, url.path) == 0 else {
            _ = unlink(temporary.path)
            throw Failure.invalid("could not atomically update replay recovery evidence")
        }
    }
}
