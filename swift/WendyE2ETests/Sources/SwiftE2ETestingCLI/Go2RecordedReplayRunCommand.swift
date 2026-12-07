import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2RecordedReplayRunCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-recorded-replay-run",
        abstract: "Run the sealed Go2 replay and controls in an admitted disposable VM.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Prepared replay directory created from the sealed corpus.")
    var prepared: String

    @Option(name: .long, help: "Exact robot serial confirmed from the reviewed plan.")
    var confirmRobotSerial: String

    @Option(name: .long, help: "Current boot UUID confirmed from this disposable VM.")
    var confirmVMBootID: String?

    @Option(name: .long, help: "Product UUID confirmed from this disposable VM.")
    var confirmVMProductUUID: String?

    @Option(
        name: .long,
        help: "New run directory under the prepared replay, reserved by a supervisor."
    )
    var outputDirectory: String?

    mutating func run() async throws {
        guard let outputDirectory else {
            throw ValidationError("The replay run must be launched by its signal supervisor.")
        }
        let output = try await Go2RecordedReplayRun.execute(
            repository: URL(
                fileURLWithPath: FileManager.default.currentDirectoryPath,
                isDirectory: true
            ),
            prepared: URL(fileURLWithPath: prepared, isDirectory: true),
            confirmedRobotSerial: confirmRobotSerial,
            confirmedBootID: confirmVMBootID,
            confirmedProductUUID: confirmVMProductUUID,
            cli: URL(fileURLWithPath: CommandLine.arguments[0]).resolvingSymlinksInPath(),
            outputDirectory: URL(fileURLWithPath: outputDirectory, isDirectory: true)
        )
        print(
            "Recorded native/kernel/OCI replay and controls passed; physical acceptance remains operator-reviewed: \(output.path)"
        )
    }
}

enum Go2RecordedReplayRun {
    struct CaseResult: Codable, Equatable {
        let passed: Bool
        let log: String
    }

    struct Evidence: Codable, Equatable {
        var physicalAcceptance = "not_run"
        let recordingSHA256: String
        let planSHA256: String
        let replayManifestSHA256: String
        var sourceHashes: [String: String] = [:]
        var replayPassed = false
        var cases: [String: CaseResult] = [:]
        var cleanup = "not_run"
        var admission: Go2ReplayAdmission.Result?
        var replaySourceCommit: String?
        var binarySHA256: [String: String]?

        private enum CodingKeys: String, CodingKey {
            case physicalAcceptance = "physical_acceptance"
            case recordingSHA256 = "recording_sha256"
            case planSHA256 = "plan_sha256"
            case replayManifestSHA256 = "replay_manifest_sha256"
            case sourceHashes = "source_hashes"
            case replayPassed = "replay_passed"
            case cases
            case cleanup
            case admission
            case replaySourceCommit = "replay_source_commit"
            case binarySHA256 = "binary_sha256"
        }
    }

    enum Failure: Error, LocalizedError {
        case invalid(String)
        case commandFailed(String, Int32)
        case unreadableReceipt(URL)
        case buildBudgetExpired

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .commandFailed(let name, let status): "\(name) failed (\(status))"
            case .unreadableReceipt(let url): "could not read replay receipt: \(url.path)"
            case .buildBudgetExpired: "Go2 replay build exceeded its 3200-second limit"
            }
        }
    }

    static func execute(
        repository: URL,
        prepared: URL,
        confirmedRobotSerial: String,
        confirmedBootID: String?,
        confirmedProductUUID: String?,
        cli: URL,
        outputDirectory: URL
    ) async throws -> URL {
        let root = repository.standardizedFileURL.resolvingSymlinksInPath()
        let currentDirectory = URL(
            fileURLWithPath: FileManager.default.currentDirectoryPath,
            isDirectory: true
        ).standardizedFileURL.resolvingSymlinksInPath()
        let preparedRoot = prepared.standardizedFileURL.resolvingSymlinksInPath()
        guard currentDirectory == root else {
            throw Failure.invalid("run this command from the reviewed WendyOS checkout root")
        }

        let initialPrepared = try verifyPrepared(
            preparedRoot,
            serial: confirmedRobotSerial,
            expectedManifestSHA256: nil
        )
        try await Go2ReplayPreflightCommand.execute(phase: .host)

        let output = try outputURL(under: preparedRoot, requested: outputDirectory)
        do {
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
        } catch {
            throw Failure.invalid("could not create private replay output: \(error)")
        }
        try requirePrivateOutput(output)

        var environment = ProcessInfo.processInfo.environment
        environment["WENDY_GO2_VM_BOOT_ID"] = confirmedBootID ?? ""
        environment["WENDY_GO2_VM_PRODUCT_UUID"] = confirmedProductUUID ?? ""
        environment["WENDY_GO2_RECORDING"] =
            preparedRoot
            .appendingPathComponent("corpus", isDirectory: true).path

        var evidence = Evidence(
            recordingSHA256: initialPrepared.manifest.recordingSHA256,
            planSHA256: initialPrepared.manifest.planSHA256,
            replayManifestSHA256: initialPrepared.manifestSHA256
        )
        try writeEvidence(evidence, output: output)
        var commandNumber = 0
        var ownedLabel: String?
        var namespaceDrained = true
        var caseStateURL: URL?

        func run(
            _ arguments: [String],
            timeout: Int,
            name: String? = nil
        ) async throws -> (Int32, URL) {
            commandNumber += 1
            let log = output.appendingPathComponent(
                name ?? String(format: "command-%02d.log", commandNumber)
            )
            let status = try await Go2OwnedCommand.execute(
                command: arguments,
                timeoutSeconds: timeout,
                log: log
            )
            return (status, log)
        }

        do {
            let admissionEnvironment = admissionEnvironment(cli: cli, environment: environment)
            let (admissionStatus, admissionLog) = try await run(
                ["sudo", "-n"] + admissionEnvironment + [cli.path, "go2-replay-admission"],
                timeout: 120
            )
            guard admissionStatus == 0 else {
                throw Failure.commandFailed(
                    "Go2 VM admission (see \(admissionLog.path))",
                    admissionStatus
                )
            }
            evidence.admission = try decodeReceipt(
                Go2ReplayAdmission.Result.self,
                from: admissionLog
            )

            try await Go2ReplayPreflightCommand.execute(
                phase: .media,
                output: output,
                overallLimitSeconds: 720
            )

            let buildClock = ContinuousClock()
            let buildDeadline = buildClock.now.advanced(by: .seconds(3200))
            let build = try await Go2ReplayBuild.prepare(
                repository: root,
                output: output,
                processDirectory: currentDirectory,
                runCommand: { arguments, requestedTimeout, log in
                    let remaining = Int(
                        buildClock.now.duration(to: buildDeadline).components.seconds
                    )
                    guard remaining > 15 else { throw Failure.buildBudgetExpired }
                    return try await Go2OwnedCommand.execute(
                        command: arguments,
                        timeoutSeconds: min(requestedTimeout, remaining - 15),
                        log: log
                    )
                }
            )
            evidence.replaySourceCommit = build.replaySourceCommit
            evidence.binarySHA256 = build.binarySHA256
            evidence.sourceHashes = build.sourceHashes
            try writeJSON(build, to: output.appendingPathComponent("build-inputs.log"))

            let cases =
                [
                    MediaSourceMutationReceipt(
                        name: "normal",
                        expectedError: "",
                        sourcePaths: []
                    )
                ] + build.mutations

            for replayCase in cases {
                let label =
                    "ci-go2-"
                    + UUID().uuidString.lowercased()
                    .replacingOccurrences(of: "-", with: "").prefix(12)
                let stateURL = output.appendingPathComponent("case-state-\(replayCase.name).json")
                caseStateURL = stateURL
                ownedLabel = String(label)
                namespaceDrained = false

                let caseArguments =
                    [
                        "env",
                        "PATH=\(environment["PATH", default: ""])",
                        "WENDY_GO2_VM_BOOT_ID=\(environment["WENDY_GO2_VM_BOOT_ID", default: ""])",
                        "WENDY_GO2_VM_PRODUCT_UUID=\(environment["WENDY_GO2_VM_PRODUCT_UUID", default: ""])",
                        "WENDY_GO2_RECORDING=\(environment["WENDY_GO2_RECORDING", default: ""])",
                        cli.path,
                        "go2-replay-case",
                        "--repository", root.path,
                        "--prepared", preparedRoot.path,
                        "--output", output.path,
                        "--case-name", replayCase.name,
                        "--replay-source-commit", build.replaySourceCommit,
                        "--manifest-sha256", initialPrepared.manifestSHA256,
                        "--confirmed-robot-serial", confirmedRobotSerial,
                        "--camera-label", String(label),
                    ]
                    + (replayCase.expectedError.isEmpty
                        ? [] : ["--expected-error", replayCase.expectedError])

                let (caseStatus, caseLog) = try await run(caseArguments, timeout: 400)
                if FileManager.default.fileExists(atPath: stateURL.path) {
                    let state = try decodeReceipt(Go2ReplayCaseWorkflow.State.self, from: stateURL)
                    ownedLabel = state.ownedLabel
                    namespaceDrained = state.namespaceDrained
                    evidence.cleanup = state.cleanup
                }
                guard caseStatus == 0 else {
                    throw Failure.commandFailed(
                        "Go2 replay case \(replayCase.name) (see \(caseLog.path))",
                        caseStatus
                    )
                }
                let state = try decodeReceipt(Go2ReplayCaseWorkflow.State.self, from: stateURL)
                guard state.passed, state.ownedLabel == nil, state.namespaceDrained else {
                    throw Failure.unreadableReceipt(stateURL)
                }
                ownedLabel = nil
                namespaceDrained = true
                evidence.cleanup = state.cleanup
                evidence.cases[replayCase.name] = CaseResult(
                    passed: true,
                    log: URL(fileURLWithPath: state.log ?? caseLog.path).lastPathComponent
                )
            }
            evidence.replayPassed = true
        } catch {
            if let caseStateURL, FileManager.default.fileExists(atPath: caseStateURL.path) {
                if let state = try? decodeReceipt(
                    Go2ReplayCaseWorkflow.State.self,
                    from: caseStateURL
                ) {
                    ownedLabel = state.ownedLabel
                    namespaceDrained = state.namespaceDrained
                    evidence.cleanup = state.cleanup
                } else {
                    namespaceDrained = false
                    evidence.cleanup =
                        "case state unreadable; retained owned node \(ownedLabel ?? "unknown")"
                }
            }

            if let label = ownedLabel {
                evidence.replayPassed = false
                guard label.range(of: #"^ci-go2-[a-f0-9]{12}$"#, options: .regularExpression) != nil
                else {
                    evidence.cleanup = "invalid ownership label; retained resources"
                    try writeEvidence(evidence, output: output)
                    throw error
                }
                if namespaceDrained {
                    do {
                        let env = admissionEnvironment(cli: cli, environment: environment)
                        let (status, _) = try await run(
                            ["sudo", "-n"] + env + [
                                cli.path, "go2-camera-cleanup", "--label", label,
                            ],
                            timeout: 120
                        )
                        guard status == 0 else {
                            throw Failure.commandFailed("exact-label camera cleanup", status)
                        }
                        ownedLabel = nil
                        evidence.cleanup =
                            "owned namespace drained and exact-label node removed after failure"
                    } catch {
                        evidence.cleanup = "cleanup failed; retained resources: \(error)"
                    }
                } else {
                    evidence.cleanup = "namespace drain uncertain; retained owned node \(label)"
                }
            }

            try writeEvidence(evidence, output: output)
            if ownedLabel == nil { try removeTestBinaries(from: output) }
            throw error
        }

        try writeEvidence(evidence, output: output)
        try removeTestBinaries(from: output)
        return output
    }

    private static func verifyPrepared(
        _ prepared: URL,
        serial: String,
        expectedManifestSHA256: String?
    ) throws -> (manifest: Go2RecordingArchiveContract.Manifest, manifestSHA256: String) {
        try Go2RecordingArchiveContract.verifyPreparedReplay(
            archive: prepared.appendingPathComponent("corpus", isDirectory: true),
            plan: prepared.appendingPathComponent("plan.json"),
            provenance: prepared.appendingPathComponent("provenance", isDirectory: true),
            replayManifest: prepared.appendingPathComponent("replay.json"),
            confirmedSerial: serial,
            expectedManifestSHA256: expectedManifestSHA256
        )
    }

    private static func admissionEnvironment(
        cli: URL,
        environment: [String: String]
    ) -> [String] {
        var values = [
            "env", "PATH=\(environment["PATH", default: ""])",
            "WENDY_SWIFT_E2E_TESTING_BIN=\(cli.path)",
        ]
        for key in [
            "GITHUB_ACTIONS", "RUNNER_ENVIRONMENT", "WENDY_GO2_VM_BOOT_ID",
            "WENDY_GO2_VM_PRODUCT_UUID", "WENDY_GO2_RECORDING",
        ] {
            values.append("\(key)=\(environment[key, default: ""])")
        }
        return values
    }

    static func requirePrivateOutput(_ output: URL) throws {
        var metadata = stat()
        guard lstat(output.path, &metadata) == 0,
            (metadata.st_mode & S_IFMT) == S_IFDIR,
            (metadata.st_mode & 0o077) == 0
        else {
            throw Failure.invalid("replay output must be an existing private directory")
        }
    }

    static func outputURL(under preparedRoot: URL, requested: URL?) throws -> URL {
        let root = preparedRoot.standardizedFileURL.resolvingSymlinksInPath()
        let output: URL
        if let requested {
            output = requested.standardizedFileURL
        } else {
            let runName =
                "run-" + UUID().uuidString.lowercased().replacingOccurrences(of: "-", with: "")
            output = root.appendingPathComponent(runName, isDirectory: true)
        }

        let runName = output.lastPathComponent
        guard output.deletingLastPathComponent() == root,
            runName.range(of: #"^run-[a-f0-9]{32}$"#, options: .regularExpression) != nil
        else {
            throw Failure.invalid("supervisor output must be a run directory under prepared replay")
        }

        var metadata = stat()
        guard lstat(output.path, &metadata) != 0, errno == ENOENT else {
            throw Failure.invalid("supervisor output directory already exists")
        }
        return output
    }

    private static func decodeReceipt<T: Decodable>(_ type: T.Type, from url: URL) throws -> T {
        let data = try Data(contentsOf: url)
        return try JSONDecoder().decode(type, from: data)
    }

    private static func writeJSON<T: Encodable>(_ value: T, to url: URL) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        var data = try encoder.encode(value)
        data.append(0x0a)
        try data.write(to: url, options: .atomic)
    }

    private static func writeEvidence(_ evidence: Evidence, output: URL) throws {
        try writeJSON(evidence, to: output.appendingPathComponent("evidence.json"))
    }

    static func removeTestBinaries(from output: URL) throws {
        let names = try FileManager.default.contentsOfDirectory(atPath: output.path)
            .filter { $0.hasSuffix(".test") }
        for name in names {
            let path = output.appendingPathComponent(name)
            var metadata = stat()
            guard lstat(path.path, &metadata) == 0, (metadata.st_mode & S_IFMT) == S_IFREG else {
                throw Failure.invalid("refusing to remove non-regular replay output \(name)")
            }
        }
        for name in names {
            let path = output.appendingPathComponent(name)
            guard unlink(path.path) == 0 else {
                throw Failure.invalid(
                    "could not remove owned replay binary \(name): errno \(errno)"
                )
            }
        }
    }
}
