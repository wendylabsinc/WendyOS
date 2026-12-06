import ArgumentParser
import Dispatch
import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

struct ROSScopePreparationCommand: AsyncParsableCommand {
    #if os(Linux)
        private static let subcommands: [any ParsableCommand.Type] = [
            Prepare.self, ROSScopeRuntimeCommand.self, ROSScopeRuntimeInnerCommand.self,
        ]
    #else
        private static let subcommands: [any ParsableCommand.Type] = [
            Prepare.self, ROSScopeRuntimeCommand.self,
        ]
    #endif

    static let configuration = CommandConfiguration(
        commandName: "ros-scope",
        abstract: "Prepare the pinned ROS runtime fixture.",
        subcommands: subcommands
    )

    struct Prepare: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            abstract: "Build and verify the disposable ROS scope image and Go controls."
        )

        @Option(name: .long, help: "Output directory, which must not already exist.")
        var output: String

        @Option(name: .long, help: "WendyOS repository root.")
        var repository: String = "."

        mutating func run() async throws {
            #if os(macOS) || os(Linux)
                let preparation = try await ROSScopeRuntimePreparation(
                    repository: URL(fileURLWithPath: repository, isDirectory: true),
                    output: URL(fileURLWithPath: output, isDirectory: true),
                    environment: nil
                )
                let cancellation = ROSPreparationSignalCancellation()
                defer { cancellation.restore() }
                let operation = Task { try await preparation.run() }
                cancellation.install(operation)
                try await operation.value
            #else
                throw ValidationError("ROS scope preparation requires macOS or Linux.")
            #endif
        }
    }
}

#if os(macOS) || os(Linux)
    final class ROSScopeRuntimePreparation {
        static let base =
            "ros:humble-ros-base@sha256:d9f14e84747bea639a65e00cf871d2c68ae55385d2acf6239614de0cadb41dcc"
        static let labelKey = "dev.wendy.regression.ros-scope"
        static let sourceNames = [
            "go/internal/agent/containerd/ros2_scope_runtime_test.go",
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/ROSScopeRuntimeCommand.swift",
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/ROSScopeRuntimeValidation.swift",
            ".github/scripts/fixtures/ros-scope-transport.py",
            ".github/scripts/fixtures/ros-scope-smoke.py",
            ".github/scripts/fixtures/ros-observer-transport.py",
            "go/simulator/go2/integration/lifecycle/observer/observe.py",
            "go/simulator/go2/integration/lifecycle/observer/wendy.json",
            "go/simulator/go2/cyclonedds.xml",
            "go/internal/agent/containerd/ros2_observer_runtime_test.go",
        ]
        static let stagedSources = [
            "ros-scope-transport.py": ".github/scripts/fixtures/ros-scope-transport.py",
            "ros-scope-smoke.py": ".github/scripts/fixtures/ros-scope-smoke.py",
            "observer-transport.py": ".github/scripts/fixtures/ros-observer-transport.py",
            "production-observe.py": "go/simulator/go2/integration/lifecycle/observer/observe.py",
            "observer-wendy.json": "go/simulator/go2/integration/lifecycle/observer/wendy.json",
            "go2-cyclonedds.xml": "go/simulator/go2/cyclonedds.xml",
        ]

        struct Manifest: Codable {
            var status = "failed"
            let base: String
            let image: String
            var cleanupErrors: [String] = []
            var architecture: String?
            var stagedSHA256: [String: String]?
            var sourceSHA256: [String: String]?
            var archiveSHA256: String?

            enum CodingKeys: String, CodingKey {
                case status, base, image, architecture
                case cleanupErrors = "cleanup_errors"
                case stagedSHA256 = "staged_sha256"
                case sourceSHA256 = "source_sha256"
                case archiveSHA256 = "archive_sha256"
            }
        }

        let repository: URL
        let output: URL
        private let environment: [String: String]?
        private let session: WendyE2ESession
        private let nonce = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
        private var manifest: Manifest

        init(repository: URL, output: URL, environment: [String: String]? = nil) async throws {
            let root = repository.standardizedFileURL.resolvingSymlinksInPath()
            let destination = output.standardizedFileURL.resolvingSymlinksInPath()
            self.repository = root
            self.output = destination
            self.environment = environment
            self.session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let image = "docker.io/library/wendy-ros-scope:" + nonce
            self.manifest = Manifest(base: Self.base, image: image)
        }

        func run() async throws {
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false
            )

            let image = "docker.io/library/wendy-ros-scope:" + nonce
            let container = "wendy-ros-scope-" + nonce
            let label = Self.labelKey + "=" + nonce
            var failure: (any Error)?

            do {
                try await prepare(image: image, container: container, label: label)
                try Task.checkCancellation()
                manifest.status = "prepared"
            } catch {
                failure = error
            }

            do {
                let session = self.session
                let environment = self.environment
                try await Task.detached {
                    try await Self.cleanup(
                        session: session,
                        environment: environment,
                        container: container,
                        image: image,
                        expectedLabel: label
                    )
                }.value
            } catch {
                manifest.cleanupErrors.append(String(describing: error))
                manifest.status = "failed"
            }

            do {
                try writeManifest(manifest)
            } catch {
                if let failure {
                    throw PreparationFailure(primary: failure, manifest: error)
                }
                throw error
            }

            guard manifest.status == "prepared", let archive = manifest.archiveSHA256 else {
                throw PreparationFailure(
                    primary: failure ?? ValidationError("ROS fixture cleanup failed."),
                    manifest: nil
                )
            }
            print("Prepared ROS scope image and controls: \(output.path) (SHA-256 \(archive))")
        }

        private func prepare(image: String, container: String, label: String) async throws {
            let builder = try await output(
                ["docker", "context", "show"],
                name: "docker-context",
                timeout: 15
            )
            let inspection = try await output(
                ["docker", "buildx", "inspect", builder],
                name: "docker-builder",
                timeout: 15
            )
            guard try Self.matches("(?m)^Driver:\\s+docker\\s*$", in: inspection) else {
                throw ValidationError("requires the current context existing docker builder")
            }

            let reportedArchitecture = try await output(
                ["docker", "info", "--format", "{{.Architecture}}"],
                name: "docker-architecture",
                timeout: 15
            )
            let architectures = [
                "aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64",
            ]
            guard let architecture = architectures[reportedArchitecture] else {
                throw ValidationError("Unsupported Docker architecture: \(reportedArchitecture)")
            }
            manifest.architecture = architecture
            manifest.sourceSHA256 = try Dictionary(
                uniqueKeysWithValues: Self.sourceNames.map { name in
                    (name, try Self.sha256(repository.appendingPathComponent(name)))
                }
            )

            let context = output.appendingPathComponent("context", isDirectory: true)
            try FileManager.default.createDirectory(at: context, withIntermediateDirectories: false)
            for (target, source) in Self.stagedSources {
                try FileManager.default.copyItem(
                    at: repository.appendingPathComponent(source),
                    to: context.appendingPathComponent(target)
                )
            }
            manifest.stagedSHA256 = try Dictionary(
                uniqueKeysWithValues: Self.stagedSources.keys.map { name in
                    (name, try Self.sha256(context.appendingPathComponent(name)))
                }
            )

            let dockerfile = output.appendingPathComponent("Dockerfile")
            let contents = """
                FROM \(Self.base)
                RUN apt-get update && apt-get install -y --no-install-recommends ros-humble-rmw-cyclonedds-cpp ros-humble-nav-msgs && rm -rf /var/lib/apt/lists/*
                ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
                COPY ros-scope-transport.py /scope.py
                COPY ros-scope-smoke.py /smoke.py
                COPY observer-transport.py production-observe.py observer-wendy.json go2-cyclonedds.xml /
                """
            try contents.write(to: dockerfile, atomically: true, encoding: .utf8)

            try await run(
                [
                    "docker", "buildx", "build", "--builder", builder, "--load", "--label",
                    label, "--tag", image, "--file", dockerfile.path, context.path,
                ],
                name: "image-build",
                timeout: 480
            )
            try await run(
                [
                    "docker", "run", "--name", container, "--label", label,
                    "--network", "none", "--cap-drop=ALL", "--security-opt=no-new-privileges",
                    "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m",
                    "--user", "\(getuid()):\(getgid())", "-e", "HOME=/tmp",
                    "-e", "ROS_LOCALHOST_ONLY=1", "-e", "ROS_DOMAIN_ID=61",
                    "-e", "RMW_IMPLEMENTATION=rmw_cyclonedds_cpp", image, "/bin/bash", "-c",
                    "source /opt/ros/humble/setup.bash && exec python3 /smoke.py",
                ],
                name: "image-smoke",
                timeout: 20
            )

            let archive = output.appendingPathComponent("ros-image.tar")
            try await run(
                ["docker", "image", "save", "--output", archive.path, image],
                name: "image-save",
                timeout: 120
            )
            manifest.archiveSHA256 = try Self.sha256(archive)

            var compileEnvironment = environment ?? ProcessInfo.processInfo.environment
            compileEnvironment["GOOS"] = "linux"
            compileEnvironment["GOARCH"] = architecture
            compileEnvironment["CGO_ENABLED"] = "0"
            try await prepareGoControls(environment: compileEnvironment)
        }

        private func prepareGoControls(environment: [String: String]) async throws {
            let client = repository.appendingPathComponent("go/internal/agent/containerd/client.go")
            let source = try String(contentsOf: client, encoding: .utf8)
            let function = "func cycloneDDSBeyondDeviceConfig("
            guard let start = source.range(of: function),
                let brace = source[start.lowerBound...].firstIndex(of: "{"),
                let end = source.range(of: "\n}\n", range: brace..<source.endIndex)
            else { throw ValidationError("ROS Go overlay source changed") }
            let signature = source[start.lowerBound..<brace]
            let replacement =
                String(source[..<start.lowerBound])
                + signature + "{ return cycloneDDSInlineConfig }"
                + String(source[end.upperBound...])

            let routes = repository.appendingPathComponent("go/internal/rtps/peripherals.go")
            let routeSource = try String(contentsOf: routes, encoding: .utf8)
            let before = "if err != nil {\n\t\treturn nil, nil\n\t}"
            guard routeSource.components(separatedBy: before).count == 2 else {
                throw ValidationError("route failure control source changed")
            }
            let controls = [
                ("old-loopback", client, replacement),
                (
                    "fail-open-routes", routes,
                    routeSource.replacingOccurrences(
                        of: before,
                        with: "if err != nil {\n\t\treturn wired, nil\n\t}"
                    )
                ),
            ]
            for (name, original, content) in controls {
                let mutant = output.appendingPathComponent(name + ".go")
                try content.write(to: mutant, atomically: true, encoding: .utf8)
                let overlay = output.appendingPathComponent(name + ".json")
                let json = try JSONSerialization.data(
                    withJSONObject: ["Replace": [original.path: mutant.path]],
                    options: [.sortedKeys]
                )
                try json.write(to: overlay, options: .atomic)
                try await run(
                    [
                        "go", "test", "-overlay", overlay.path, "-c", "-o",
                        output.appendingPathComponent(name + ".test").path,
                        "./go/internal/agent/containerd",
                    ],
                    name: name + "-compile",
                    timeout: 240,
                    environment: environment
                )
            }
        }

        private func output(
            _ arguments: [String],
            name: String,
            timeout: Int
        ) async throws -> String {
            let result = try await run(arguments, name: name, timeout: timeout)
            return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        }

        @discardableResult
        private func run(
            _ arguments: [String],
            name: String,
            timeout: Int,
            environment: [String: String]? = nil
        ) async throws -> WendyE2EShellResult {
            let executable = arguments[0]
            let log = output.appendingPathComponent(name + ".log")
            _ = FileManager.default.createFile(atPath: log.path, contents: Data())
            let result: WendyE2EShellResult
            do {
                result = try await session.run(
                    executable: executable,
                    arguments: Array(arguments.dropFirst()),
                    environment: environment ?? self.environment,
                    timeoutSeconds: timeout
                )
            } catch {
                try? Data(String(describing: error).utf8).write(to: log, options: .atomic)
                throw error
            }
            try Data((result.stdout + result.stderr).utf8).write(to: log, options: .atomic)
            guard result.status.isSuccess, !result.timedOut else {
                throw ValidationError(
                    "\(name) failed with exit \(String(describing: result.status.exitCode))"
                )
            }
            return result
        }

        private static func cleanup(
            session: WendyE2ESession,
            environment: [String: String]?,
            container: String,
            image: String,
            expectedLabel: String
        ) async throws {
            var errors: [String] = []
            for (kind, name) in [("container", container), ("image", image)] {
                do {
                    let inspected = try await session.run(
                        executable: "docker",
                        arguments: [kind, "inspect", name],
                        environment: environment,
                        timeoutSeconds: 15
                    )
                    if !inspected.status.isSuccess {
                        if inspected.stderr.contains("No such") { continue }
                        throw ValidationError(
                            inspected.stderr.trimmingCharacters(in: .whitespacesAndNewlines)
                        )
                    }
                    guard
                        let objects = try JSONSerialization.jsonObject(
                            with: Data(inspected.stdout.utf8)
                        ) as? [[String: Any]],
                        let object = objects.first,
                        let config = object["Config"] as? [String: Any],
                        let labels = config["Labels"] as? [String: String],
                        labels[Self.labelKey]
                            == expectedLabel.split(separator: "=", maxSplits: 1).last.map(
                                String.init
                            )
                    else { throw ValidationError("refusing cleanup after ownership mismatch") }

                    let arguments =
                        kind == "container"
                        ? ["container", "rm", "--force", name]
                        : ["image", "rm", name]
                    let removed = try await session.run(
                        executable: "docker",
                        arguments: arguments,
                        environment: environment,
                        timeoutSeconds: 20
                    )
                    try removed.requireSuccess()
                } catch {
                    errors.append(String(describing: error))
                }
            }
            if !errors.isEmpty { throw ValidationError(errors.joined(separator: "; ")) }
        }

        private func writeManifest(_ manifest: Manifest) throws {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            var data = try encoder.encode(manifest)
            data.append(0x0A)
            try data.write(to: output.appendingPathComponent("manifest.json"), options: .atomic)
        }

        static func sha256(_ file: URL) throws -> String {
            let descriptor = open(file.path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW)
            guard descriptor >= 0 else {
                throw ValidationError("cannot open regular input: \(file.path)")
            }
            defer { _ = close(descriptor) }
            return try WorkspaceFile.sha256 { consume in
                try WorkspaceFile.read(descriptor, limit: Int64.max, consume: consume)
            }.hex
        }

        private static func matches(_ pattern: String, in text: String) throws -> Bool {
            let expression = try NSRegularExpression(pattern: pattern)
            return expression.firstMatch(
                in: text,
                range: NSRange(text.startIndex..., in: text)
            ) != nil
        }
    }

    private struct PreparationFailure: Error, CustomStringConvertible {
        let primary: any Error
        let manifest: (any Error)?
        var description: String {
            if let manifest { return "\(primary); could not write manifest: \(manifest)" }
            return String(describing: primary)
        }
    }
#endif

#if os(macOS) || os(Linux)
    private final class ROSPreparationSignalCancellation: @unchecked Sendable {
        private var sources: [any DispatchSourceSignal] = []
        private let restoreSignalHandlers: () -> Void
        private var restored = false
        private var pendingCancellation = false
        private var operation: Task<Void, any Error>?
        private let lock = NSLock()

        init() {
            let previousInterruptHandler = signal(SIGINT, SIG_IGN)
            let previousTerminationHandler = signal(SIGTERM, SIG_IGN)
            self.restoreSignalHandlers = {
                signal(SIGINT, previousInterruptHandler)
                signal(SIGTERM, previousTerminationHandler)
            }
            self.sources = [SIGINT, SIGTERM].map { number in
                let source = DispatchSource.makeSignalSource(signal: number, queue: .global())
                source.setEventHandler { [weak self] in self?.requestCancellation() }
                source.resume()
                return source
            }
        }

        func install(_ operation: Task<Void, any Error>) {
            lock.lock()
            self.operation = operation
            let cancelImmediately = pendingCancellation
            lock.unlock()
            if cancelImmediately { operation.cancel() }
        }

        private func requestCancellation() {
            lock.lock()
            pendingCancellation = true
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
            restoreSignalHandlers()
        }

        deinit { restore() }
    }
#endif
