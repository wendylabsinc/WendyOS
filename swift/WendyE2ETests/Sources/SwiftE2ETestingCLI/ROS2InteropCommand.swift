import ArgumentParser
import Dispatch
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

struct ROS2InteropCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "ros2-interop",
        abstract: "Run the ROS 2 interoperability integration cases.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "WendyOS repository root.")
    var repository: String = "."

    @Option(name: .long, help: "Run only this Go test pattern.")
    var pattern: String?

    @Option(
        name: .long,
        help: "Run one networking scope: loopback-only, wider-discovery or isolated-app."
    )
    var scope: ROS2InteropScope?

    mutating func run() async throws {
        #if os(Linux)
            let runner = try await ROS2InteropRunner(
                repository: URL(fileURLWithPath: repository, isDirectory: true)
            )
            let cancellation = ROS2InteropSignalCancellation()
            let selectedPattern = pattern
            let selectedScope = scope
            defer { cancellation.restore() }
            let operation = Task {
                try await runner.run(pattern: selectedPattern, scope: selectedScope)
            }
            cancellation.install(operation)
            try await operation.value
        #else
            throw ValidationError("ROS 2 interoperability runs require Linux.")
        #endif
    }
}

enum ROS2InteropScope: String, ExpressibleByArgument, CaseIterable {
    case loopbackOnly = "loopback-only"
    case widerDiscovery = "wider-discovery"
    case isolatedApp = "isolated-app"

    var goTestPattern: String {
        switch self {
        case .loopbackOnly, .widerDiscovery:
            "^TestROS2Node"
        case .isolatedApp:
            "^TestIsolatedROS2App"
        }
    }

    var requiredTests: [String] {
        switch self {
        case .loopbackOnly, .widerDiscovery:
            [
                "TestROS2NodesReceiveTemperatureSamples",
                "TestROS2NodesReceiveRawByteSamples",
                "TestROS2NodeReceivesAPairedTemperatureSensor",
            ]
        case .isolatedApp:
            ["TestIsolatedROS2AppReceivesAPairedTemperatureSensor"]
        }
    }

    var dockerArguments: [String] {
        switch self {
        case .loopbackOnly:
            ["--network", "none"]
        case .widerDiscovery:
            []
        case .isolatedApp:
            ["--network", "none", "--cap-add", "SYS_ADMIN", "--cap-add", "NET_ADMIN"]
        }
    }

    var testEnvironment: [String: String] {
        switch self {
        case .loopbackOnly:
            [:]
        case .widerDiscovery:
            [
                "WENDY_ROS2_INTEROP_LOCALHOST_ONLY": "0",
                "CYCLONEDDS_URI": Self.cycloneConfiguration,
            ]
        case .isolatedApp:
            ["WENDY_ROS2_INTEROP_NETNS": "1"]
        }
    }

    static let cycloneConfiguration =
        "<CycloneDDS><Domain><General><Interfaces><NetworkInterface name=\"lo\" multicast=\"true\"/><NetworkInterface autodetermine=\"true\"/></Interfaces></General><Discovery><ParticipantIndex>auto</ParticipantIndex><Peers><Peer address=\"127.0.0.1\"/></Peers></Discovery><SharedMemory><Enable>false</Enable></SharedMemory></Domain></CycloneDDS>"

    static func selection(scope: Self?, pattern: String?) -> [Self] {
        if let scope { return [scope] }
        return pattern == nil ? allCases : [.loopbackOnly]
    }
}

enum ROS2InteropCommandEnvironment {
    static func goCrossCompile(
        host: [String: String],
        architecture: String
    ) -> [String: String] {
        var environment = host
        environment["CGO_ENABLED"] = "0"
        environment["GOOS"] = "linux"
        environment["GOARCH"] = architecture
        return environment
    }
}

struct ROS2InteropTestResult {
    let succeeds: Bool
    let exitCode: Int?
    let timedOut: Bool
    let output: String

    func requirePasses(_ names: [String], scope: ROS2InteropScope) throws {
        guard succeeds, !timedOut else {
            throw ValidationError(
                "\(scope.rawValue) failed with exit \(String(describing: exitCode))"
            )
        }
        let lines = output.split(separator: "\n")
        guard !lines.contains(where: { $0.hasPrefix("--- SKIP:") }) else {
            throw ValidationError("\(scope.rawValue) skipped a ROS 2 interoperability case")
        }
        guard !lines.contains(where: { $0.hasPrefix("--- FAIL:") }) else {
            throw ValidationError(
                "\(scope.rawValue) reported a failing ROS 2 interoperability case"
            )
        }
        guard lines.contains(where: { $0.hasPrefix("--- PASS: Test") }) else {
            throw ValidationError("\(scope.rawValue) ran no ROS 2 interoperability tests")
        }
        for name in names {
            let prefix = "--- PASS: \(name) "
            guard lines.contains(where: { $0.hasPrefix(prefix) }) else {
                throw ValidationError("\(scope.rawValue) did not pass \(name)")
            }
        }
    }
}

#if os(Linux)
    private struct ROS2InteropRunner {
        static let base =
            "ros:humble-ros-base@sha256:d9f14e84747bea639a65e00cf871d2c68ae55385d2acf6239614de0cadb41dcc"
        static let imageLabel = "dev.wendy.e2e.ros2-interop"
        static let packageExecutables = [
            ("rtps.test", "./internal/rtps"),
            ("ros2sensor.test", "./internal/agent/ros2sensor"),
        ]

        let repository: URL
        let session: WendyE2ESession
        let nonce = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()

        init(repository: URL) async throws {
            let root = repository.standardizedFileURL.resolvingSymlinksInPath()
            self.repository = root
            self.session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
        }

        func run(pattern: String?, scope: ROS2InteropScope?) async throws {
            let output = FileManager.default.temporaryDirectory
                .appendingPathComponent("wendy-ros2-interop-\(nonce)", isDirectory: true)
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false
            )
            let image = "wendy-rtps-publisher-interop:\(nonce)"
            let label = "\(Self.imageLabel)=\(nonce)"
            let selectedScopes = ROS2InteropScope.selection(scope: scope, pattern: pattern)
            let containers = selectedScopes.map {
                "wendy-rtps-interop-\(nonce)-\($0.rawValue)"
            }
            var failure: (any Error)?

            do {
                try await prepare(output: output, image: image, label: label)
                for (selected, container) in zip(selectedScopes, containers) {
                    try await runPass(
                        selected,
                        pattern: pattern ?? selected.goTestPattern,
                        output: output,
                        image: image,
                        label: label,
                        container: container
                    )
                }
                try Task.checkCancellation()
            } catch {
                failure = error
            }

            let repository = self.repository
            let cleanup = Task.detached {
                try await Self.cleanup(
                    repository: repository,
                    containers: containers,
                    image: image,
                    label: label
                )
            }
            var cleanupSucceeded = false
            do {
                try await cleanup.value
                cleanupSucceeded = true
            } catch {
                if failure == nil { failure = error }
                print("ROS 2 cleanup failed; retained work at \(output.path): \(error)")
            }

            if cleanupSucceeded {
                do {
                    try FileManager.default.removeItem(at: output)
                } catch {
                    if failure == nil { failure = error }
                }
            }

            if let failure { throw failure }
            try Task.checkCancellation()
            print("ROS 2 interoperability scopes passed.")
        }

        private func prepare(output: URL, image: String, label: String) async throws {
            let architecture = try await command(
                ["docker", "info", "--format", "{{.Architecture}}"],
                name: "docker-architecture",
                timeout: 15
            ).trimmingCharacters(in: .whitespacesAndNewlines)
            let goArchitecture: String
            switch architecture {
            case "aarch64", "arm64": goArchitecture = "arm64"
            case "x86_64", "amd64": goArchitecture = "amd64"
            default: throw ValidationError("Unsupported Docker architecture: \(architecture)")
            }

            let buildEnvironment = ROS2InteropCommandEnvironment.goCrossCompile(
                host: ProcessInfo.processInfo.environment,
                architecture: goArchitecture
            )
            for (executable, package) in Self.packageExecutables {
                try await run(
                    [
                        "go", "-C", repository.appendingPathComponent("go").path,
                        "test", "-c", "-o", output.appendingPathComponent(executable).path,
                        package,
                    ],
                    name: "compile-\(executable)",
                    timeout: 240,
                    environment: buildEnvironment
                )
            }

            let subscriber = repository.appendingPathComponent(
                "go/internal/rtps/testdata/ros2_interop_subscriber.py"
            )
            try FileManager.default.copyItem(
                at: subscriber,
                to: output.appendingPathComponent("ros2_interop_subscriber.py")
            )
            let context = output.appendingPathComponent("image-context", isDirectory: true)
            try FileManager.default.createDirectory(at: context, withIntermediateDirectories: false)
            let dockerfile = context.appendingPathComponent("Dockerfile")
            let contents = """
                FROM \(Self.base)
                RUN apt-get update && apt-get install -y --no-install-recommends ros-humble-rmw-cyclonedds-cpp && rm -rf /var/lib/apt/lists/*
                """
            try contents.write(to: dockerfile, atomically: true, encoding: .utf8)
            try await run(
                [
                    "docker", "build", "--quiet", "--label", label, "--tag", image,
                    "--file", dockerfile.path, context.path,
                ],
                name: "image-build",
                timeout: 480
            )
        }

        private func runPass(
            _ scope: ROS2InteropScope,
            pattern: String,
            output: URL,
            image: String,
            label: String,
            container: String
        ) async throws {
            print("=== \(scope.rawValue) ===")
            var createArguments = [
                "docker", "create", "--name", container, "--label", label,
                "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only",
                "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m", "-e", "HOME=/tmp",
                "-e", "ROS_LOG_DIR=/tmp/ros-logs", "-e",
                "WENDY_ROS2_INTEROP_SUBSCRIBER=/work/ros2_interop_subscriber.py",
            ]
            createArguments += scope.dockerArguments
            createArguments += [
                "--mount", "type=bind,source=\(output.path),target=/work,readonly",
                image, "/bin/bash", "-c",
                "source /opt/ros/humble/setup.bash && exec /bin/sleep 900",
            ]
            try await run(createArguments, name: "\(scope.rawValue)-create", timeout: 20)
            try await run(
                ["docker", "start", container],
                name: "\(scope.rawValue)-start",
                timeout: 20
            )
            var testEnvironment = scope.testEnvironment
            testEnvironment["WENDY_ROS2_INTEROP_SUBSCRIBER"] =
                "/work/ros2_interop_subscriber.py"
            if let verbose = ProcessInfo.processInfo.environment["WENDY_ROS2_INTEROP_VERBOSE"] {
                testEnvironment["WENDY_ROS2_INTEROP_VERBOSE"] = verbose
            }
            let tests = try await runPackageTests(
                container: container,
                pattern: pattern,
                environment: testEnvironment,
                scope: scope
            )
            let combined = tests.map(\.output).joined(separator: "\n")
            let result = ROS2InteropTestResult(
                succeeds: tests.allSatisfy(\.succeeds),
                exitCode: tests.first(where: { !$0.succeeds })?.exitCode ?? 0,
                timedOut: tests.contains(where: \.timedOut),
                output: combined
            )
            try result.requirePasses(
                pattern == scope.goTestPattern ? scope.requiredTests : [],
                scope: scope
            )
        }

        private func runPackageTests(
            container: String,
            pattern: String,
            environment: [String: String],
            scope: ROS2InteropScope
        ) async throws -> [ROS2InteropTestResult] {
            var results: [ROS2InteropTestResult] = []
            for (executable, _) in Self.packageExecutables {
                var args = ["docker", "exec"]
                for (key, value) in environment.sorted(by: { $0.key < $1.key }) {
                    args += ["--env", "\(key)=\(value)"]
                }
                args += [
                    container, "/bin/bash", "-c",
                    "source /opt/ros/humble/setup.bash && exec \"$@\"",
                    "ros2-interop", "/work/\(executable)", "-test.run", pattern, "-test.v",
                    "-test.count=1", "-test.timeout", "900s",
                ]
                let result = try await session.run(
                    executable: args[0],
                    arguments: Array(args.dropFirst()),
                    timeoutSeconds: 900
                )
                let output = result.stdout + result.stderr
                print(output, terminator: output.hasSuffix("\n") || output.isEmpty ? "" : "\n")
                results.append(
                    ROS2InteropTestResult(
                        succeeds: result.status.isSuccess,
                        exitCode: result.status.exitCode,
                        timedOut: result.timedOut,
                        output: output
                    )
                )
                if !result.status.isSuccess || result.timedOut {
                    throw ValidationError("\(scope.rawValue) failed in \(executable)")
                }
            }
            return results
        }

        private static func cleanup(
            repository: URL,
            containers: [String],
            image: String,
            label: String
        ) async throws {
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: repository.path
            )
            var failures: [String] = []
            for container in containers {
                do {
                    try await removeOwned(
                        session: session,
                        kind: "container",
                        name: container,
                        label: label
                    )
                } catch {
                    failures.append("container \(container): \(error)")
                }
            }
            do {
                try await removeOwned(session: session, kind: "image", name: image, label: label)
            } catch {
                failures.append("image \(image): \(error)")
            }
            guard failures.isEmpty else {
                throw ValidationError(failures.joined(separator: "; "))
            }
        }

        private static func removeOwned(
            session: WendyE2ESession,
            kind: String,
            name: String,
            label: String
        ) async throws {
            let inspection = try await session.run(
                executable: "docker",
                arguments: [kind, "inspect", name],
                timeoutSeconds: 15
            )
            if !inspection.status.isSuccess, inspection.stderr.contains("No such") { return }
            try inspection.requireSuccess()
            guard
                let objects = try JSONSerialization.jsonObject(
                    with: Data(inspection.stdout.utf8)
                ) as? [[String: Any]],
                let config = objects.first?["Config"] as? [String: Any],
                let labels = config["Labels"] as? [String: String],
                labels[imageLabel]
                    == label.split(separator: "=", maxSplits: 1).last.map(String.init)
            else { throw ValidationError("refusing to remove unowned Docker \(kind) \(name)") }
            let noun = kind == "container" ? "container" : "image"
            let removal = try await session.run(
                executable: "docker",
                arguments: [noun, "rm", "--force", name],
                timeoutSeconds: 20
            )
            try removal.requireSuccess()
        }

        @discardableResult
        private func run(
            _ arguments: [String],
            name: String,
            timeout: Int,
            environment: [String: String]? = nil
        ) async throws -> WendyE2EShellResult {
            let result = try await session.run(
                executable: arguments[0],
                arguments: Array(arguments.dropFirst()),
                environment: environment,
                timeoutSeconds: timeout
            )
            let text = result.stdout + result.stderr
            guard result.status.isSuccess, !result.timedOut else {
                if !text.isEmpty { print(text, terminator: text.hasSuffix("\n") ? "" : "\n") }
                throw ValidationError(
                    "\(name) failed with exit \(String(describing: result.status.exitCode))"
                )
            }
            return result
        }

        private func command(
            _ arguments: [String],
            name: String,
            timeout: Int
        ) async throws -> String {
            let result = try await run(arguments, name: name, timeout: timeout)
            return result.stdout
        }
    }

    private final class ROS2InteropSignalCancellation: @unchecked Sendable {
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
    }
#endif
