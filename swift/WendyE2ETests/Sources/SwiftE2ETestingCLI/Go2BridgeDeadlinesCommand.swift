import ArgumentParser
import Dispatch
import Foundation
import WendyE2ETesting

#if canImport(Crypto)
    import Crypto
#endif

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2BridgeDeadlinesCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-bridge-deadlines",
        abstract: "Run the Go2 ROS bridge and Patrol transport acceptance cases.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "WendyOS repository root.")
    var repository = "."

    @Option(name: .long, help: "New directory for logs and test evidence.")
    var output: String

    mutating func run() async throws {
        #if os(Linux) || os(macOS)
            let runner = try await Go2BridgeDeadlinesRunner(
                repository: URL(fileURLWithPath: repository, isDirectory: true),
                output: URL(fileURLWithPath: output, isDirectory: true)
            )
            let cancellation = Go2BridgeSignalCancellation()
            defer { cancellation.restore() }
            let operation = Task { try await runner.run() }
            cancellation.install(operation)
            try await operation.value
        #else
            throw ValidationError("Go2 bridge deadline checks require a POSIX host.")
        #endif
    }
}

private struct Go2BridgeDeadlinesRunner {
    private static let imageLabel = "dev.wendy.regression.go2"
    private static let serviceTestPath = "go/internal/agent/services"
    private static let deadlineFixture = "go/ros2/go2-bridge/tests/command_deadlines_test.py"
    private static let patrolFixture = "go/ros2/go2-bridge/tests/patrol_transport_test.py"
    private static let patrolSource = "go/simulator/go2/examples/patrol"

    let repository: URL
    let output: URL
    let session: WendyE2ESession
    private let durations = Go2RunDurations()
    let nonce = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()

    private var image: String { "wendy-go2-deadline:\(nonce)" }
    private var network: String { "wendy-go2-\(nonce)" }
    private var label: String { "\(Self.imageLabel)=\(nonce)" }

    init(repository: URL, output: URL) async throws {
        self.repository = repository.standardizedFileURL.resolvingSymlinksInPath()
        self.output = output.standardizedFileURL
        self.session = try await WendyE2ESession.begin(
            for: .current,
            workingDirectory: self.repository.path
        )
    }

    func run() async throws {
        let files = FileManager.default
        try files.createDirectory(at: output, withIntermediateDirectories: false)
        var summary = Go2DeadlineSummary(base: Go2BridgeDeadlineContract.base)
        summary.sourceSHA256 = try sourceDigests()
        let image = self.image
        let network = self.network
        let label = self.label
        var containers: [String] = []
        var networkMayExist = false
        var imageMayExist = false
        var failure: (any Error)?
        let binary = output.appendingPathComponent("services.test")
        let mutantBinary = output.appendingPathComponent("no-lease.test")

        do {
            let builder = try await outputOf(["docker", "context", "show"], name: "docker-context")
            let description = try await outputOf(
                ["docker", "buildx", "inspect", builder],
                name: "docker-builder"
            )
            guard
                description.split(separator: "\n").contains(where: {
                    $0.trimmingCharacters(in: .whitespacesAndNewlines) == "Driver: docker"
                })
            else {
                throw Go2BridgeDeadlineError.contractFailure(
                    "requires the current context's existing docker driver"
                )
            }

            let architecture = try await outputOf(
                ["docker", "info", "--format", "{{.Architecture}}"],
                name: "docker-architecture"
            ).trimmingCharacters(in: .whitespacesAndNewlines)
            let buildEnvironment = try Go2BridgeDeadlineContract.goCrossCompileEnvironment(
                host: ProcessInfo.processInfo.environment,
                architecture: architecture
            )
            summary.architecture = buildEnvironment["GOARCH"]

            let bridge = repository.appendingPathComponent("go/ros2/go2-bridge", isDirectory: true)
            let source = repository.appendingPathComponent(Self.patrolSource, isDirectory: true)
            let sourceDockerfile =
                repository
                .appendingPathComponent("go/ros2/go2-bridge/Dockerfile")
            let dockerfileText = try String(contentsOf: sourceDockerfile, encoding: .utf8)
            let floatingBase = "FROM ros:humble-ros-base"
            guard dockerfileText.hasPrefix(floatingBase + "\n") else {
                throw Go2BridgeDeadlineError.contractFailure(
                    "review the Go2 bridge image base before changing the fixture"
                )
            }
            let pinnedDockerfile = output.appendingPathComponent("Dockerfile")
            let pinnedText = dockerfileText.replacingOccurrences(
                of: floatingBase,
                with: "FROM \(Go2BridgeDeadlineContract.base)",
                range: dockerfileText
                    .startIndex..<dockerfileText.index(
                        dockerfileText.startIndex,
                        offsetBy: floatingBase.count
                    )
            )
            try Data(pinnedText.utf8).write(to: pinnedDockerfile, options: .atomic)

            // Register ownership before each create/build request so cleanup also
            // handles a command that times out after Docker accepted the request.
            imageMayExist = true
            try await requireSuccess(
                [
                    "docker", "buildx", "build", "--builder", builder, "--load",
                    "--label", label, "--tag", image,
                    "--file", pinnedDockerfile.path, bridge.path,
                ],
                name: "image-build",
                timeout: 600,
                log: "image-build.log"
            )
            summary.imageID = try await outputOf(
                ["docker", "image", "inspect", "--format", "{{.Id}}", image],
                name: "image-id"
            ).trimmingCharacters(in: .whitespacesAndNewlines)

            try await requireSuccess(
                ["go", "test", "-c", "-o", binary.path, "./\(Self.serviceTestPath)"],
                name: "compile",
                timeout: 240,
                environment: buildEnvironment,
                log: "compile.log"
            )
            let production = repository.appendingPathComponent(
                "go/internal/agent/services/unitree_robot_service.go"
            )
            let productionText = try String(contentsOf: production, encoding: .utf8)
            let beforeLease = "s.armLease(req.GetSerial(), gen, link)"
            guard productionText.components(separatedBy: beforeLease).count == 2 else {
                throw Go2BridgeDeadlineError.sourceControlDrift("disabled-move-lease")
            }
            let mutant = output.appendingPathComponent("no-lease.go")
            try Data(
                productionText.replacingOccurrences(
                    of: beforeLease,
                    with: "_ = gen // regression: no move expiry"
                ).utf8
            ).write(to: mutant, options: .atomic)
            let overlay = output.appendingPathComponent("no-lease.json")
            try writeJSON(
                ["Replace": [production.path: mutant.path]],
                to: overlay
            )
            try await requireSuccess(
                [
                    "go", "test", "-overlay", overlay.path, "-c", "-o", mutantBinary.path,
                    "./\(Self.serviceTestPath)",
                ],
                name: "compile-control",
                timeout: 240,
                environment: buildEnvironment,
                log: "compile-control.log"
            )

            let node = bridge.appendingPathComponent("go2_bridge/node.py")
            let nodeText = try String(contentsOf: node, encoding: .utf8)
            let beforePosture = "if mapped[0] in POSTURE_COMMANDS:"
            guard nodeText.components(separatedBy: beforePosture).count == 2 else {
                throw Go2BridgeDeadlineError.sourceControlDrift("synchronous-posture")
            }
            let synchronous = output.appendingPathComponent("synchronous-node.py")
            try Data(
                nodeText.replacingOccurrences(
                    of: beforePosture,
                    with: "if False:  # regression: block the ROS executor"
                ).utf8
            ).write(to: synchronous, options: .atomic)

            networkMayExist = true
            _ = try await requireSuccess(
                ["docker", "network", "create", "--internal", "--label", label, network],
                name: "network-create",
                timeout: 15
            )

            let deadlineCases = [
                ("normal", binary, Optional<URL>.none),
                ("synchronous-posture", binary, Optional(synchronous)),
                ("disabled-move-lease", mutantBinary, Optional<URL>.none),
            ]
            for (name, executable, patch) in deadlineCases {
                try Task.checkCancellation()
                let container = "wendy-go2-\(nonce)-\(name)"
                containers.append(container)
                try await createDeadlineContainer(
                    name: container,
                    caseName: name,
                    executable: executable,
                    patch: patch,
                    image: image,
                    network: network,
                    label: label
                )
                let outcome = try await run(
                    ["docker", "start", "--attach", container],
                    name: name,
                    timeout: 100,
                    log: "\(name).log"
                )
                let caseResult = output.appendingPathComponent("\(name).json")
                let record = try readJSONObject(caseResult)
                guard
                    Go2BridgeDeadlineContract.acceptsDeadline(
                        name: name,
                        exitCode: outcome.exitCode,
                        timedOut: outcome.timedOut,
                        log: outcome.output,
                        result: record
                    )
                else {
                    throw Go2BridgeDeadlineError.contractFailure(
                        "Go2 deadline case failed outside its intended boundary: \(name)"
                    )
                }
                summary.cases.append(
                    Go2DeadlineCase(
                        name: name,
                        exitCode: outcome.exitCode,
                        expectedFailure: name != "normal"
                    )
                )
            }

            let patrol = try await runPatrol(
                output: output.appendingPathComponent("patrol", isDirectory: true),
                source: source,
                bridge: bridge,
                fixture: repository.appendingPathComponent(Self.patrolFixture),
                image: image,
                network: network,
                label: label,
                containers: &containers
            )
            summary.patrol = patrol
            summary.status = "passed"
            try Task.checkCancellation()
        } catch {
            failure = error
        }

        var cleanupErrors: [String] = []
        let cleanup = Task.detached {
            try await Self.cleanup(
                repository: self.repository,
                containers: containers,
                network: network,
                networkMayExist: networkMayExist,
                image: image,
                imageMayExist: imageMayExist,
                nonce: nonce
            )
        }
        do {
            try await cleanup.value
        } catch {
            cleanupErrors.append(String(describing: error))
            summary.status = "failed"
        }
        for artifact in [binary, mutantBinary] where files.fileExists(atPath: artifact.path) {
            do {
                try files.removeItem(at: artifact)
            } catch {
                cleanupErrors.append("compiled test binary \(artifact.lastPathComponent): \(error)")
                summary.status = "failed"
            }
        }
        summary.cleanupErrors = cleanupErrors
        summary.durationsSeconds = durations.snapshot()
        try writeJSON(summary, to: output.appendingPathComponent("summary.json"))

        if !cleanupErrors.isEmpty {
            throw Go2BridgeDeadlineError.contractFailure(
                "Go2 owned resource cleanup failed; evidence retained at \(output.path): "
                    + cleanupErrors.joined(separator: "; ")
            )
        }
        if let failure {
            throw Go2BridgeDeadlineError.contractFailure(
                "Go2 bridge deadline fixture failed; evidence retained at \(output.path): \(failure)"
            )
        }
        print("Go2 deadline evidence: \(output.path)")
    }

    private func sourceDigests() throws -> [String: String] {
        let paths = [
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2BridgeDeadlinesCommand.swift",
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2BridgeDeadlineContract.swift",
            "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2BridgeDeadlineCommandTests.swift",
            "go/internal/agent/services/unitree_ros_runtime_test.go",
            "go/internal/agent/services/unitree_robot_service.go",
            "go/ros2/go2-bridge/tests/command_deadlines_test.py",
            "go/ros2/go2-bridge/Dockerfile",
            Self.patrolFixture,
            "go/ros2/go2-bridge/go2_bridge/node.py",
            "go/simulator/go2/examples/patrol/ros_app.py",
            "go/simulator/go2/examples/patrol/patrol.py",
            "go/simulator/go2/examples/patrol/go2_io.py",
            "go/ros2/go2-bridge/tests/patrol_transport_test.py",
            ".github/scripts/fixtures/g1-coke/expert-ci-input.json",
            "Examples/G1CokeDemo/assets.lock.json",
        ]
        return try Dictionary(
            uniqueKeysWithValues: paths.map { path in
                (path, try Self.sha256(repository.appendingPathComponent(path)))
            }
        )
    }

    private static func sha256(_ file: URL) throws -> String {
        #if canImport(Crypto)
            let digest = SHA256.hash(data: try Data(contentsOf: file))
            return digest.map { String(format: "%02x", $0) }.joined()
        #else
            throw Go2BridgeDeadlineError.contractFailure(
                "Swift Crypto is unavailable on this host."
            )
        #endif
    }

    private static var containerUser: String {
        #if os(Linux) || os(macOS)
            "\(getuid()):\(getgid())"
        #else
            "0:0"
        #endif
    }

    private func runPatrol(
        output: URL,
        source: URL,
        bridge: URL,
        fixture: URL,
        image: String,
        network: String,
        label: String,
        containers: inout [String]
    ) async throws -> PatrolSummary {
        let files = FileManager.default
        try files.createDirectory(at: output, withIntermediateDirectories: false)
        let appSource = try String(
            contentsOf: source.appendingPathComponent("ros_app.py"),
            encoding: .utf8
        )
        let plans = try Go2BridgeDeadlineContract.patrolPlans(source: appSource)
        var summary = PatrolSummary(image: image, sourceSHA256: try sourceDigests())
        var cases: [Go2DeadlineCase] = []
        var failure: (any Error)?

        do {
            for plan in plans {
                try Task.checkCancellation()
                let work = output.appendingPathComponent(plan.name, isDirectory: true)
                let application = work.appendingPathComponent("source", isDirectory: true)
                let evidence = work.appendingPathComponent("evidence", isDirectory: true)
                try files.createDirectory(at: application, withIntermediateDirectories: true)
                try files.createDirectory(at: evidence, withIntermediateDirectories: false)
                try Data(plan.source.utf8).write(
                    to: application.appendingPathComponent("ros_app.py"),
                    options: .atomic
                )
                for file in ["patrol.py", "go2_io.py"] {
                    try files.copyItem(
                        at: source.appendingPathComponent(file),
                        to: application.appendingPathComponent(file)
                    )
                }
                let container = "wendy-go2-\(nonce)-patrol-\(plan.name)"
                containers.append(container)
                try await createPatrolContainer(
                    name: container,
                    plan: plan,
                    application: application,
                    fixture: fixture,
                    evidence: evidence,
                    image: image,
                    network: network,
                    label: label
                )
                let timeout = plan.name == "normal" ? 140 : 35
                let outcome = try await run(
                    ["docker", "start", "--attach", container],
                    name: "patrol-\(plan.name)",
                    timeout: timeout,
                    log: "patrol-\(plan.name).log"
                )
                let record = try readJSONObject(evidence.appendingPathComponent("result.json"))
                let failureRecord =
                    plan.name == "normal"
                    ? nil
                    : try readJSONObject(evidence.appendingPathComponent("failure-state.json"))
                guard
                    Go2BridgeDeadlineContract.acceptsPatrol(
                        name: plan.name,
                        exitCode: outcome.exitCode,
                        timedOut: outcome.timedOut,
                        result: record,
                        log: outcome.output,
                        failure: failureRecord
                    )
                else {
                    throw Go2BridgeDeadlineError.contractFailure(
                        "Patrol check failed outside its intended boundary: \(plan.name)"
                    )
                }
                cases.append(
                    Go2DeadlineCase(
                        name: plan.name,
                        exitCode: outcome.exitCode,
                        expectedFailure: plan.name != "normal"
                    )
                )
            }
            summary.cases = cases
            summary.status = "passed"
            print("PATROL_ROS_MATRIX_VERIFIED: native DDS and three source controls")
        } catch {
            failure = error
            summary.cases = cases
        }

        try writeJSON(summary, to: output.appendingPathComponent("summary.json"))
        if let failure { throw failure }
        return summary
    }

    private func createDeadlineContainer(
        name: String,
        caseName: String,
        executable: URL,
        patch: URL?,
        image: String,
        network: String,
        label: String
    ) async throws {
        var arguments = [
            "docker", "create", "--name", name, "--label", label, "--network", network,
            "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only",
            "--tmpfs", "/tmp:rw,nosuid,nodev,size=128m", "--user", Self.containerUser,
            "-e", "HOME=/tmp", "-e", "ROS_LOCALHOST_ONLY=1", "-e", "ROS_DOMAIN_ID=37",
            "-e", "RMW_IMPLEMENTATION=rmw_cyclonedds_cpp", "-e", "PYTHONPATH=/opt/go2-bridge",
            "-e", "WENDY_GO2_BRIDGE_ROS=1", "-e",
            "WENDY_GO2_BRIDGE_TEST=/checks/command_deadlines_test.py", "-e",
            "GO2_DEADLINE_EVIDENCE=/evidence/\(caseName).json",
            "-v", "\(executable.path):/services.test:ro", "-v",
            "\(repository.appendingPathComponent("go/ros2/go2-bridge/tests").path):/checks:ro",
            "-v", "\(output.path):/evidence:rw",
        ]
        if let patch {
            arguments += ["-v", "\(patch.path):/opt/go2-bridge/go2_bridge/node.py:ro"]
        }
        arguments += [
            image, "/bin/bash", "-c",
            "source /opt/go2-bridge/ros_ws/install/setup.bash && exec /services.test "
                + "-test.run ^TestGo2BridgeROSDeadlines$ -test.v -test.timeout=90s",
        ]
        try await requireSuccess(arguments, name: "create-\(caseName)", timeout: 20)
    }

    private func createPatrolContainer(
        name: String,
        plan: PatrolSourcePlan,
        application: URL,
        fixture: URL,
        evidence: URL,
        image: String,
        network: String,
        label: String
    ) async throws {
        let command =
            "source /opt/go2-bridge/ros_ws/install/setup.bash && "
            + "exec python3 /check.py --source /patrol --output /evidence"
            + (plan.caseName.map { " --case \($0)" } ?? "")
        let arguments = [
            "docker", "create", "--name", name, "--label", label, "--network", network,
            "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only",
            "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m", "--user", Self.containerUser,
            "-e", "HOME=/tmp", "-e", "ROS_LOCALHOST_ONLY=1", "-e", "ROS_DOMAIN_ID=38",
            "-e", "RMW_IMPLEMENTATION=rmw_cyclonedds_cpp", "-e", "PYTHONDONTWRITEBYTECODE=1",
            "-e", "GO2_SENSOR_CLOCK_OFFSET_SECONDS=0", "-v", "\(application.path):/patrol:ro",
            "-v", "\(fixture.path):/check.py:ro", "-v", "\(evidence.path):/evidence:rw",
            image, "/bin/bash", "-c", command,
        ]
        try await requireSuccess(arguments, name: "create-\(plan.name)", timeout: 20)
    }

    private func outputOf(_ arguments: [String], name: String) async throws -> String {
        let outcome = try await run(arguments, name: name, timeout: 15)
        guard outcome.exitCode == 0, !outcome.timedOut else {
            throw Go2BridgeDeadlineError.contractFailure(
                "\(name) failed with exit \(String(describing: outcome.exitCode))"
            )
        }
        return outcome.output.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    @discardableResult
    private func requireSuccess(
        _ arguments: [String],
        name: String,
        timeout: Int,
        environment: [String: String]? = nil,
        log: String? = nil
    ) async throws -> ProcessOutcome {
        let outcome = try await run(
            arguments,
            name: name,
            timeout: timeout,
            environment: environment,
            log: log
        )
        guard outcome.exitCode == 0, !outcome.timedOut else {
            throw Go2BridgeDeadlineError.contractFailure(
                "\(name) exited \(String(describing: outcome.exitCode))"
            )
        }
        return outcome
    }

    private func run(
        _ arguments: [String],
        name: String,
        timeout: Int,
        environment: [String: String]? = nil,
        log: String? = nil
    ) async throws -> ProcessOutcome {
        let started = ContinuousClock.now
        let result = try await session.run(
            executable: arguments[0],
            arguments: Array(arguments.dropFirst()),
            environment: environment,
            timeoutSeconds: timeout
        )
        let text = result.stdout + result.stderr
        if let log {
            try Data(text.utf8).write(to: output.appendingPathComponent(log), options: .atomic)
        } else if !text.isEmpty {
            print(text, terminator: text.hasSuffix("\n") ? "" : "\n")
        }
        let components = started.duration(to: .now).components
        let durationSeconds =
            Double(components.seconds)
            + Double(components.attoseconds) / 1_000_000_000_000_000_000
        durations.record(name, seconds: durationSeconds)
        return ProcessOutcome(
            exitCode: result.status.exitCode,
            timedOut: result.timedOut,
            output: text
        )
    }

    private func readJSONObject(_ file: URL) throws -> [String: Any] {
        guard
            let value = try JSONSerialization.jsonObject(with: Data(contentsOf: file))
                as? [String: Any]
        else {
            throw Go2BridgeDeadlineError.contractFailure(
                "expected a JSON object in \(file.lastPathComponent)"
            )
        }
        return value
    }

    private func writeJSON<T: Encodable>(_ value: T, to file: URL) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.keyEncodingStrategy = .convertToSnakeCase
        let data = try encoder.encode(value)
        try data.write(to: file, options: .atomic)
        if !data.isEmpty, data.last != 0x0a {
            var newlineTerminated = data
            newlineTerminated.append(0x0a)
            try newlineTerminated.write(to: file, options: .atomic)
        }
    }

    private static func cleanup(
        repository: URL,
        containers: [String],
        network: String,
        networkMayExist: Bool,
        image: String,
        imageMayExist: Bool,
        nonce: String
    ) async throws {
        let session = try await WendyE2ESession.begin(
            for: .current,
            workingDirectory: repository.path
        )
        var errors: [String] = []
        for container in containers {
            do {
                try await removeOwned(
                    session: session,
                    kind: "container",
                    name: container,
                    nonce: nonce
                )
            } catch { errors.append("container \(container): \(error)") }
        }
        if networkMayExist {
            do {
                try await removeOwned(
                    session: session,
                    kind: "network",
                    name: network,
                    nonce: nonce
                )
            } catch { errors.append("network \(network): \(error)") }
        }
        if imageMayExist {
            do {
                try await removeOwned(session: session, kind: "image", name: image, nonce: nonce)
            } catch { errors.append("image \(image): \(error)") }
        }
        guard errors.isEmpty else {
            throw Go2BridgeDeadlineError.contractFailure(errors.joined(separator: "; "))
        }
    }

    private static func removeOwned(
        session: WendyE2ESession,
        kind: String,
        name: String,
        nonce: String
    ) async throws {
        let inspection = try await session.run(
            executable: "docker",
            arguments: [kind, "inspect", name],
            timeoutSeconds: 15
        )
        if !inspection.status.isSuccess,
            inspection.stderr.localizedCaseInsensitiveContains("no such")
                || inspection.stderr.localizedCaseInsensitiveContains("not found")
        {
            return
        }
        try inspection.requireSuccess()
        let data = Data(inspection.stdout.utf8)
        let label: String?
        if kind == "network" {
            guard let objects = try JSONSerialization.jsonObject(with: data) as? [[String: Any]]
            else {
                throw Go2BridgeDeadlineError.contractFailure("invalid Docker network inspection")
            }
            label = (objects.first?["Labels"] as? [String: String])?[Self.imageLabel]
        } else {
            guard let objects = try JSONSerialization.jsonObject(with: data) as? [[String: Any]],
                let config = objects.first?["Config"] as? [String: Any]
            else {
                throw Go2BridgeDeadlineError.contractFailure("invalid Docker \(kind) inspection")
            }
            label = (config["Labels"] as? [String: String])?[Self.imageLabel]
        }
        guard label == nonce else {
            throw Go2BridgeDeadlineError.contractFailure(
                "refusing to remove unowned Docker \(kind) \(name)"
            )
        }
        let arguments =
            kind == "container"
            ? ["docker", "container", "rm", "--force", name]
            : ["docker", kind, "rm", name]
        let removal = try await session.run(
            executable: arguments[0],
            arguments: Array(arguments.dropFirst()),
            timeoutSeconds: 20
        )
        try removal.requireSuccess()
    }
}

private struct ProcessOutcome {
    let exitCode: Int?
    let timedOut: Bool
    let output: String
}

private struct Go2DeadlineCase: Encodable {
    let name: String
    let exitCode: Int?
    let expectedFailure: Bool
}

private struct Go2DeadlineSummary: Encodable {
    var status = "failed"
    let base: String
    var cases: [Go2DeadlineCase] = []
    var cleanupErrors: [String] = []
    var sourceSHA256: [String: String] = [:]
    var durationsSeconds: [String: Double] = [:]
    var architecture: String?
    var imageID: String?
    var patrol: PatrolSummary?
}

private struct PatrolSummary: Encodable {
    var status = "failed"
    let physicalRobot = false
    let image: String
    var cases: [Go2DeadlineCase] = []
    let sourceSHA256: [String: String]
}

private final class Go2RunDurations: @unchecked Sendable {
    private let lock = NSLock()
    private var values: [String: Double] = [:]

    func record(_ name: String, seconds: Double) {
        lock.lock()
        values[name] = seconds
        lock.unlock()
    }

    func snapshot() -> [String: Double] {
        lock.lock()
        defer { lock.unlock() }
        return values
    }
}

private final class Go2BridgeSignalCancellation: @unchecked Sendable {
    #if os(Linux) || os(macOS)
        private var sources: [any DispatchSourceSignal] = []
        private let restoreHandlers: () -> Void
        private var restored = false
        private var pending = false
        private var operation: Task<Void, any Error>?
        private let lock = NSLock()

        init() {
            let oldInterrupt = signal(SIGINT, SIG_IGN)
            let oldTermination = signal(SIGTERM, SIG_IGN)
            restoreHandlers = {
                signal(SIGINT, oldInterrupt)
                signal(SIGTERM, oldTermination)
            }
            sources = [SIGINT, SIGTERM].map { number in
                let source = DispatchSource.makeSignalSource(signal: number, queue: .global())
                source.setEventHandler { [weak self] in self?.cancel() }
                source.resume()
                return source
            }
        }

        func install(_ operation: Task<Void, any Error>) {
            lock.lock()
            self.operation = operation
            let cancel = pending
            lock.unlock()
            if cancel { operation.cancel() }
        }

        private func cancel() {
            lock.lock()
            pending = true
            let operation = self.operation
            lock.unlock()
            operation?.cancel()
        }

        func restore() {
            lock.lock()
            defer { lock.unlock() }
            guard !restored else { return }
            restored = true
            for source in sources { source.cancel() }
            restoreHandlers()
        }

        deinit { restore() }
    #else
        init() {}

        func install(_ operation: Task<Void, any Error>) {}

        func restore() {}
    #endif
}
