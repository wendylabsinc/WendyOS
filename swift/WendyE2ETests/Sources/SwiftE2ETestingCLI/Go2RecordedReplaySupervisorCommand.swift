import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2RecordedReplaySupervisorCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-recorded-replay-supervise",
        abstract: "Run the sealed Go2 replay and recover its owned resources on interruption.",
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

    mutating func run() async throws {
        try await Go2RecordedReplaySupervisor.execute(
            prepared: URL(fileURLWithPath: prepared, isDirectory: true),
            confirmedRobotSerial: confirmRobotSerial,
            confirmedBootID: confirmVMBootID,
            confirmedProductUUID: confirmVMProductUUID,
            cli: URL(fileURLWithPath: CommandLine.arguments[0]).resolvingSymlinksInPath()
        )
    }
}

enum Go2RecordedReplaySupervisor {
    static let runTimeoutSeconds = 7200
    static let recoveryTimeoutSeconds = 160

    struct Plan: Equatable {
        let output: URL
        let environment: [String: String]
        let coordinatorCommand: [String]
        let recoveryCommand: [String]
        let supervisorLog: URL
        let recoveryLog: URL

        func recoveryCommand(coordinatorSucceeded: Bool) -> [String] {
            coordinatorSucceeded ? recoveryCommand + ["--coordinator-succeeded"] : recoveryCommand
        }

        func finalLogURL(_ name: String) -> URL {
            output.appendingPathComponent(name)
        }
    }

    enum Failure: Error, LocalizedError {
        case invalid(String)
        case replay(Int32, String?, Int32?, String?, URL, URL)
        case recovery(Int32?, String?, URL)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .replay(
                let status,
                let coordinatorError,
                let recoveryStatus,
                let recoveryError,
                let coordinatorLog,
                let recoveryLog
            ):
                "Swift Go2 replay coordinator failed (\(status)); \(coordinatorError ?? "no launch error"); coordinator log: \(coordinatorLog.path); recovery status: \(recoveryStatus.map(String.init) ?? "not run"); \(recoveryError ?? "no recovery launch error"); recovery log: \(recoveryLog.path)"
            case .recovery(let status, let error, let log):
                "Swift Go2 recovery did not verify (\(status.map(String.init) ?? "not run")); \(error ?? "no recovery launch error"); recovery log: \(log.path)"
            }
        }
    }

    static func plan(
        prepared: URL,
        output: URL,
        cli: URL,
        confirmedRobotSerial: String,
        confirmedBootID: String?,
        confirmedProductUUID: String?,
        inheritedEnvironment: [String: String]
    ) throws -> Plan {
        let preparedRoot = prepared.standardizedFileURL.resolvingSymlinksInPath()
        let outputRoot = output.standardizedFileURL
        guard outputRoot.deletingLastPathComponent() == preparedRoot,
            outputRoot.lastPathComponent.range(
                of: #"^run-[a-f0-9]{32}$"#,
                options: .regularExpression
            ) != nil,
            !confirmedRobotSerial.isEmpty,
            !confirmedRobotSerial.utf8.contains(0),
            !cli.path.utf8.contains(0)
        else {
            throw Failure.invalid(
                "invalid prepared path, run directory, CLI, or robot confirmation"
            )
        }

        var environment = inheritedEnvironment
        environment["WENDY_SWIFT_E2E_TESTING_BIN"] = cli.path
        environment["WENDY_GO2_VM_BOOT_ID"] = confirmedBootID ?? ""
        environment["WENDY_GO2_VM_PRODUCT_UUID"] = confirmedProductUUID ?? ""
        environment["WENDY_GO2_RECORDING"] =
            preparedRoot.appendingPathComponent("corpus", isDirectory: true).path

        var coordinator = [
            cli.path,
            "go2-recorded-replay-run",
            "--prepared", preparedRoot.path,
            "--confirm-robot-serial", confirmedRobotSerial,
            "--output-directory", outputRoot.path,
        ]
        if let confirmedBootID {
            coordinator += ["--confirm-vm-boot-id", confirmedBootID]
        }
        if let confirmedProductUUID {
            coordinator += ["--confirm-vm-product-uuid", confirmedProductUUID]
        }

        let recovery = [
            cli.path,
            "go2-replay-recover",
            "--prepared", preparedRoot.path,
            "--output-directory", outputRoot.path,
        ]
        return Plan(
            output: outputRoot,
            environment: environment,
            coordinatorCommand: coordinator,
            recoveryCommand: recovery,
            supervisorLog: preparedRoot.appendingPathComponent(
                outputRoot.lastPathComponent + ".supervisor.log"
            ),
            recoveryLog: preparedRoot.appendingPathComponent(
                outputRoot.lastPathComponent + ".recovery.log"
            )
        )
    }

    static func execute(
        prepared: URL,
        confirmedRobotSerial: String,
        confirmedBootID: String?,
        confirmedProductUUID: String?,
        cli: URL,
        environment inheritedEnvironment: [String: String] = ProcessInfo.processInfo.environment
    ) async throws {
        #if os(Linux) || os(macOS)
            guard cli.isFileURL, FileManager.default.isExecutableFile(atPath: cli.path),
                FileManager.default.fileExists(atPath: prepared.path),
                isDirectory(prepared.standardizedFileURL.resolvingSymlinksInPath())
            else {
                throw Failure.invalid("the Swift CLI and prepared replay directory must exist")
            }
            _ = try WendyE2ESession.processRunnerPath()
            let root = try repositoryRoot(
                from: URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
            )
            guard FileManager.default.changeCurrentDirectoryPath(root.path) else {
                throw Failure.invalid("could not enter the WendyOS checkout root")
            }

            let preparedRoot = prepared.standardizedFileURL.resolvingSymlinksInPath()
            let runName =
                "run-" + UUID().uuidString.lowercased().replacingOccurrences(of: "-", with: "")
            let output = preparedRoot.appendingPathComponent(runName, isDirectory: true)
            guard !pathExists(output) else {
                throw Failure.invalid("refusing to reuse a Go2 replay run directory")
            }
            let plan = try plan(
                prepared: preparedRoot,
                output: output,
                cli: cli,
                confirmedRobotSerial: confirmedRobotSerial,
                confirmedBootID: confirmedBootID,
                confirmedProductUUID: confirmedProductUUID,
                inheritedEnvironment: inheritedEnvironment
            )

            var coordinatorStatus: Int32 = 125
            var coordinatorError: String?
            do {
                coordinatorStatus = try await Go2OwnedCommand.execute(
                    command: plan.coordinatorCommand,
                    timeoutSeconds: runTimeoutSeconds,
                    log: plan.supervisorLog,
                    environment: plan.environment,
                    maximumTimeoutSeconds: runTimeoutSeconds
                )
            } catch {
                coordinatorError = error.localizedDescription
            }

            var recoveryStatus: Int32?
            var recoveryError: String?
            if pathExists(output) {
                do {
                    recoveryStatus = try await Go2OwnedCommand.execute(
                        command: plan.recoveryCommand(coordinatorSucceeded: coordinatorStatus == 0),
                        timeoutSeconds: recoveryTimeoutSeconds,
                        log: plan.recoveryLog,
                        environment: plan.environment
                    )
                } catch {
                    recoveryError = error.localizedDescription
                }

                if recoveryStatus == 0 {
                    try moveLog(plan.supervisorLog, to: plan.finalLogURL("supervisor.log"))
                    try moveLog(plan.recoveryLog, to: plan.finalLogURL("recovery.log"))
                }
            }

            let coordinatorLog =
                recoveryStatus == 0 ? plan.finalLogURL("supervisor.log") : plan.supervisorLog
            let recoveryLog =
                recoveryStatus == 0 ? plan.finalLogURL("recovery.log") : plan.recoveryLog

            guard coordinatorStatus == 0 else {
                throw Failure.replay(
                    coordinatorStatus,
                    coordinatorError,
                    recoveryStatus,
                    recoveryError,
                    coordinatorLog,
                    recoveryLog
                )
            }
            guard recoveryStatus == 0 else {
                throw Failure.recovery(recoveryStatus, recoveryError, recoveryLog)
            }
            print(
                "Recorded native/kernel/OCI replay and controls passed; physical acceptance remains operator-reviewed: \(output.path)"
            )
        #else
            throw Failure.invalid("Go2 recorded replay supervision requires macOS or Linux")
        #endif
    }

    private static func repositoryRoot(from current: URL) throws -> URL {
        var candidate = current.standardizedFileURL.resolvingSymlinksInPath()
        while true {
            let package = candidate.appendingPathComponent("swift/WendyE2ETests/Package.swift")
            let goModule = candidate.appendingPathComponent("go/go.mod")
            let workflow = candidate.appendingPathComponent(".github/workflows/go-tests.yml")
            if isRegularFile(package), isRegularFile(goModule), isRegularFile(workflow) {
                return candidate
            }
            let parent = candidate.deletingLastPathComponent()
            guard parent != candidate else {
                throw Failure.invalid("run this command from inside the WendyOS checkout")
            }
            candidate = parent
        }
    }

    private static func moveLog(_ source: URL, to destination: URL) throws {
        guard pathExists(source), !pathExists(destination) else {
            throw Failure.invalid(
                "cannot move supervisor evidence without overwriting an existing file"
            )
        }
        try FileManager.default.moveItem(at: source, to: destination)
    }

    private static func pathExists(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0
    }

    private static func isDirectory(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFDIR
    }

    private static func isRegularFile(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFREG
    }
}
