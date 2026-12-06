import ArgumentParser
import Dispatch
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

struct ROSScopeRuntimeCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "runtime",
        abstract: "Run the isolated ROS namespace visibility cases."
    )

    @Option(name: .long, help: "Prepared ROS scope directory.")
    var prepared: String

    @Option(name: .long, help: "WendyOS repository root.")
    var repository: String = "."

    @Option(name: .long, help: "The existing containerd integration-test binary.")
    var integrationBinary: String

    mutating func run() async throws {
        #if os(Linux)
            let runner = try await ROSScopeRuntimeRunner(
                repository: URL(fileURLWithPath: repository, isDirectory: true),
                prepared: URL(fileURLWithPath: prepared, isDirectory: true),
                integrationBinary: URL(fileURLWithPath: integrationBinary)
            )
            let cancellation = ROSRuntimeSignalCancellation()
            defer { cancellation.restore() }
            let operation = Task { try await runner.runAll() }
            cancellation.install(operation)
            try await operation.value
        #else
            throw ValidationError("ROS namespace runtime checks require Linux.")
        #endif
    }
}

#if os(Linux)
    struct ROSScopeRuntimeInnerCommand: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            commandName: "runtime-inner",
            abstract: "Private namespace entry for the ROS runtime command.",
            shouldDisplay: false
        )

        @Option(name: .long) var binary: String
        @Option(name: .long) var prepared: String
        @Option(name: .long) var repository: String
        @Option(name: .long) var work: String
        @Option(name: .long) var caseName: String
        @Option(name: .long) var parentMount: String
        @Option(name: .long) var parentNetwork: String
        @Option(name: .long) var parentPID: String

        mutating func run() async throws {
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: repository
            )
            var fixture = try ROSScopeRuntimeInner(
                binary: URL(fileURLWithPath: binary),
                prepared: URL(fileURLWithPath: prepared, isDirectory: true),
                repository: URL(fileURLWithPath: repository, isDirectory: true),
                work: URL(fileURLWithPath: work, isDirectory: true),
                caseName: caseName,
                parentNamespaces: [
                    "mnt": parentMount, "net": parentNetwork, "pid": parentPID,
                ],
                environment: ProcessInfo.processInfo.environment,
                session: session
            )
            do {
                try await fixture.run()
            } catch {
                await fixture.finishFailure(error)
                throw ExitCode.failure
            }
        }
    }

    struct ROSScopeRuntimeRunner {
        let repository: URL
        let prepared: URL
        let integrationBinary: URL
        let cli: URL
        let environment: [String: String]
        let session: WendyE2ESession

        init(repository: URL, prepared: URL, integrationBinary: URL) async throws {
            guard ProcessInfo.processInfo.environment["GITHUB_ACTIONS"] == "true",
                ProcessInfo.processInfo.environment["RUNNER_ENVIRONMENT"] == "github-hosted",
                geteuid() == 0
            else {
                throw ValidationError(
                    "ROS runtime requires a disposable hosted Linux runner as root"
                )
            }
            self.repository = repository.standardizedFileURL.resolvingSymlinksInPath()
            self.prepared = prepared.standardizedFileURL.resolvingSymlinksInPath()
            self.integrationBinary = integrationBinary.standardizedFileURL.resolvingSymlinksInPath()
            self.cli = URL(fileURLWithPath: CommandLine.arguments[0]).resolvingSymlinksInPath()
            guard FileManager.default.isExecutableFile(atPath: self.integrationBinary.path),
                FileManager.default.isExecutableFile(atPath: self.cli.path)
            else { throw ValidationError("ROS runtime requires executable test binaries") }
            _ = try ROSScopePreparedRuntime.verify(
                prepared: self.prepared,
                repository: self.repository
            )
            self.environment = ProcessInfo.processInfo.environment
            self.session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: self.repository.path
            )
        }

        func runAll() async throws {
            for runtimeCase in ROSScopeRuntimeCase.allCases {
                try await run(runtimeCase)
            }
        }

        private func run(_ runtimeCase: ROSScopeRuntimeCase) async throws {
            let binary =
                runtimeCase.binaryName.map {
                    prepared.appendingPathComponent($0)
                } ?? integrationBinary
            guard FileManager.default.isExecutableFile(atPath: binary.path) else {
                throw ValidationError("missing ROS test binary for \(runtimeCase.rawValue)")
            }
            let work = FileManager.default.temporaryDirectory.appendingPathComponent(
                "wendy-ros-scope." + UUID().uuidString,
                isDirectory: true
            )
            try FileManager.default.createDirectory(
                at: work,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let parentNamespaces = try ROSNamespaceIdentity.read(["mnt", "net", "pid"])
            guard let parentMount = parentNamespaces["mnt"],
                let parentNetwork = parentNamespaces["net"],
                let parentPID = parentNamespaces["pid"]
            else { throw ValidationError("could not read parent namespace identities") }
            var namespaceStarted = false
            var namespaceDrained = false
            var interrupted = false
            var caseFailure: (any Error)?
            let log = prepared.appendingPathComponent(runtimeCase.rawValue + ".log")
            let cleanup = prepared.appendingPathComponent(runtimeCase.rawValue + "-cleanup.json")

            do {
                namespaceStarted = true
                let process = try await session.startProcess(
                    executable: "/usr/bin/unshare",
                    arguments: [
                        "--mount", "--net", "--pid", "--fork", "--kill-child=KILL",
                        "--propagation", "private", "--mount-proc", cli.path,
                        "ros-scope", "runtime-inner",
                        "--binary", binary.path,
                        "--prepared", prepared.path,
                        "--repository", repository.path,
                        "--work", work.path,
                        "--case-name", runtimeCase.rawValue,
                        "--parent-mount", parentMount,
                        "--parent-network", parentNetwork,
                        "--parent-pid", parentPID,
                    ],
                    environment: environment,
                    capture: .boundedTranscript,
                    timeoutSeconds: 155,
                    terminationGraceSeconds: 5,
                    transcriptLimit: 16 * 1024 * 1024
                )
                do {
                    let exit = try await process.wait(deadline: .now + .seconds(150))
                    namespaceDrained = exit.signal == 0 && !exit.timedOut && exit.code < 124
                    let stdout = String(decoding: try await process.stdoutSnapshot(), as: UTF8.self)
                    let stderr = String(decoding: try await process.stderrSnapshot(), as: UTF8.self)
                    try writeLog(stdout + stderr, to: log)
                    guard exit.isSuccess else {
                        throw ValidationError(
                            "\(runtimeCase.rawValue) namespace exited \(exit.code), signal \(exit.signal), timeout=\(exit.timedOut)"
                        )
                    }
                    try validateResult(runtimeCase, output: stdout)
                } catch {
                    try? await process.cleanup()
                    let stdout = String(
                        decoding: (try? await process.stdoutSnapshot()) ?? [],
                        as: UTF8.self
                    )
                    let stderr = String(
                        decoding: (try? await process.stderrSnapshot()) ?? [],
                        as: UTF8.self
                    )
                    try? writeLog(stdout + stderr + "\nFAIL: \(error)\n", to: log)
                    throw error
                }
            } catch {
                interrupted = Task.isCancelled
                caseFailure = error
            }

            let retained: Bool
            do {
                retained = try await cleanupOwnedWork(
                    work,
                    namespaceStarted: namespaceStarted,
                    namespaceDrained: namespaceDrained,
                    interrupted: interrupted
                )
            } catch {
                retained = true
                caseFailure = caseFailure ?? error
            }
            let receipt = CleanupReceipt(
                status: retained ? "retained-uncertain" : "removed",
                work: work.path
            )
            try writeJSON(receipt, to: cleanup)
            if let caseFailure { throw caseFailure }
            guard !retained else { throw ValidationError("ROS namespace cleanup was uncertain") }
            print(String(decoding: try Data(contentsOf: log), as: UTF8.self), terminator: "")
        }

        private func validateResult(_ runtimeCase: ROSScopeRuntimeCase, output: String) throws {
            let resultURL = prepared.appendingPathComponent(runtimeCase.rawValue + "-result.json")
            let result = try CoverageIO.read(resultURL)
            guard result["status"] as? String == "passed",
                result["case"] as? String == runtimeCase.rawValue,
                let code = result["test_exit_code"] as? Int
            else { throw ValidationError("ROS runtime result receipt is incomplete") }
            try runtimeCase.validate(testExitCode: code, output: output)
        }

        private func cleanupOwnedWork(
            _ work: URL,
            namespaceStarted: Bool,
            namespaceDrained: Bool,
            interrupted: Bool
        ) async throws -> Bool {
            if interrupted || (namespaceStarted && !namespaceDrained) {
                return try ROSScopeRuntimeCleanup.finish(
                    work: work,
                    interrupted: interrupted,
                    namespaceStarted: namespaceStarted,
                    namespaceDrained: namespaceDrained,
                    mountedWork: false
                )
            }
            let mounts = try await session.run(
                executable: "findmnt",
                arguments: ["-rn", "-o", "TARGET"],
                environment: environment,
                timeoutSeconds: 10
            )
            try mounts.requireSuccess()
            let foundMount = mounts.stdout.split(whereSeparator: \.isNewline).contains {
                $0 == Substring(work.path) || $0.hasPrefix(Substring(work.path + "/"))
            }
            return try ROSScopeRuntimeCleanup.finish(
                work: work,
                interrupted: interrupted,
                namespaceStarted: namespaceStarted,
                namespaceDrained: namespaceDrained,
                mountedWork: foundMount
            )
        }

        private func writeLog(_ value: String, to url: URL) throws {
            try Data(value.utf8).write(to: url, options: .atomic)
        }

        private func writeJSON<Value: Encodable>(_ value: Value, to url: URL) throws {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            var data = try encoder.encode(value)
            data.append(0x0A)
            try data.write(to: url, options: .atomic)
        }

        private struct CleanupReceipt: Encodable {
            let status: String
            let work: String
        }
    }

    struct ROSScopeRuntimeInner {
        let binary: URL
        let prepared: URL
        let repository: URL
        let work: URL
        let caseName: ROSScopeRuntimeCase
        let parentNamespaces: [String: String]
        let environment: [String: String]
        let session: WendyE2ESession
        private var transcript = ""
        private var containerd: WendyE2ELiveProcess?

        init(
            binary: URL,
            prepared: URL,
            repository: URL,
            work: URL,
            caseName: String,
            parentNamespaces: [String: String],
            environment: [String: String],
            session: WendyE2ESession
        ) throws {
            guard let value = ROSScopeRuntimeCase(rawValue: caseName) else {
                throw ValidationError("unknown ROS runtime case: \(caseName)")
            }
            self.binary = binary
            self.prepared = prepared
            self.repository = repository
            self.work = work
            self.caseName = value
            self.parentNamespaces = parentNamespaces
            self.environment = environment
            self.session = session
        }

        mutating func run() async throws {
            try verifyNamespace()
            try await command("mount", ["--make-rprivate", "/"], timeout: 10)
            try await command("mount", ["-t", "tmpfs", "tmpfs", "/run"], timeout: 10)
            for path in ["/run/netns", "/run/ros-cgroup", "/run/ros-runtime"] {
                try FileManager.default.createDirectory(
                    atPath: path,
                    withIntermediateDirectories: true
                )
            }
            try await command(
                "mount",
                ["--rbind", "/sys/fs/cgroup", "/run/ros-cgroup"],
                timeout: 15
            )
            try await command(
                "mount",
                ["-t", "sysfs", "-o", "ro,nosuid,nodev,noexec", "sysfs", "/sys"],
                timeout: 15
            )
            try await command(
                "mount",
                ["--rbind", "/run/ros-cgroup", "/sys/fs/cgroup"],
                timeout: 15
            )
            try await configureNetwork()

            // Veth lacks a physical sysfs device link; provide only that marker privately.
            try FileManager.default.createDirectory(
                atPath: "/run/ros-sys-net/lo",
                withIntermediateDirectories: true
            )
            for name in ["uplink0", "periph0"] {
                try FileManager.default.createDirectory(
                    atPath: "/run/ros-sys-net/\(name)/device",
                    withIntermediateDirectories: true
                )
            }
            try await command(
                "mount",
                ["--bind", "/run/ros-sys-net", "/sys/class/net"],
                timeout: 10
            )

            var childEnvironment = environment
            childEnvironment["XDG_RUNTIME_DIR"] = "/run/ros-runtime"
            childEnvironment["WENDY_ROS_SCOPE_NAMESPACE"] = "1"
            childEnvironment["WENDY_ROS_SCOPE_WORK"] = work.path
            childEnvironment["WENDY_ROS_SCOPE_PREPARED"] = prepared.path
            childEnvironment["WENDY_ROS_SCOPE_ARCHIVE"] =
                prepared.appendingPathComponent("ros-image.tar").path
            let preparedRuntime = try ROSScopePreparedRuntime.verify(
                prepared: prepared,
                repository: repository
            )
            childEnvironment["WENDY_ROS_SCOPE_IMAGE"] = try imageName(preparedRuntime.manifest)

            let socket = work.appendingPathComponent("containerd.sock")
            try write(
                "version = 2\ndisabled_plugins = [\"io.containerd.grpc.v1.cri\"]\n",
                to: work.appendingPathComponent("config.toml")
            )
            containerd = try await session.startProcess(
                executable: "containerd",
                arguments: [
                    "--config", work.appendingPathComponent("config.toml").path,
                    "--root", work.appendingPathComponent("root").path,
                    "--state", work.appendingPathComponent("state").path,
                    "--address", socket.path,
                ],
                environment: childEnvironment,
                capture: .boundedTranscript,
                timeoutSeconds: 150,
                terminationGraceSeconds: 2,
                transcriptLimit: 4 * 1024 * 1024
            )
            try await waitForContainerd(socket: socket, environment: childEnvironment)
            try await command(
                "ctr",
                ["--address", socket.path, "version"],
                timeout: 10,
                environment: childEnvironment
            )

            var testEnvironment = childEnvironment
            testEnvironment["WENDY_CONTAINERD_INTEGRATION"] = socket.path
            let test = try await session.run(
                executable: binary.path,
                arguments: [
                    "-test.run", caseName.testSelection, "-test.v", "-test.count=1",
                    "-test.timeout=120s",
                ],
                environment: testEnvironment,
                timeoutSeconds: 125,
                recording: .publicCommand
            )
            transcript += test.stdout + test.stderr
            try validateTest(test)
            try await stopContainerd()
            try writeResult(test.status.exitCode ?? 128 + Int(test.status.terminationSignal ?? 0))
            try writeTranscript()
        }

        mutating func finishFailure(_ error: any Error) async {
            do { try await stopContainerd() } catch {
                transcript += "\ncontainerd cleanup failed: \(error)\n"
            }
            transcript += "\nFAIL: \(error)\n"
            try? writeTranscript()
        }

        private mutating func verifyNamespace() throws {
            let current = try ROSNamespaceIdentity.read(["mnt", "net", "pid"])
            for kind in ["mnt", "net", "pid"] {
                guard current[kind] != parentNamespaces[kind] else {
                    throw ValidationError("\(kind) namespace was not isolated")
                }
            }
        }

        private mutating func configureNetwork() async throws {
            try await command("ip", ["link", "set", "lo", "up"], timeout: 10)
            for peer in ["uplink", "peripheral"] {
                try await command("ip", ["netns", "add", peer], timeout: 10)
                try await command(
                    "ip",
                    ["netns", "exec", peer, "ip", "link", "set", "lo", "up"],
                    timeout: 10
                )
            }
            try await command(
                "ip",
                ["link", "add", "uplink0", "type", "veth", "peer", "name", "external0"],
                timeout: 10
            )
            try await command("ip", ["link", "set", "external0", "netns", "uplink"], timeout: 10)
            try await command("ip", ["addr", "add", "192.0.2.1/24", "dev", "uplink0"], timeout: 10)
            try await command(
                "ip",
                ["-6", "addr", "add", "fd00:2266:1::1/64", "dev", "uplink0", "nodad"],
                timeout: 10
            )
            try await command("ip", ["link", "set", "uplink0", "up"], timeout: 10)
            try await command(
                "ip",
                [
                    "netns", "exec", "uplink", "ip", "addr", "add", "192.0.2.2/24", "dev",
                    "external0",
                ],
                timeout: 10
            )
            try await command(
                "ip",
                [
                    "netns", "exec", "uplink", "ip", "-6", "addr", "add", "fd00:2266:1::2/64",
                    "dev", "external0", "nodad",
                ],
                timeout: 10
            )
            try await command(
                "ip",
                ["netns", "exec", "uplink", "ip", "link", "set", "external0", "up"],
                timeout: 10
            )
            try await command(
                "ip",
                ["route", "add", "default", "via", "192.0.2.2", "dev", "uplink0"],
                timeout: 10
            )
            try await command(
                "ip",
                ["-6", "route", "add", "default", "via", "fd00:2266:1::2", "dev", "uplink0"],
                timeout: 10
            )
            try await command(
                "ip",
                ["link", "add", "periph0", "type", "veth", "peer", "name", "cable0"],
                timeout: 10
            )
            try await command("ip", ["link", "set", "cable0", "netns", "peripheral"], timeout: 10)
            try await command(
                "ip",
                ["addr", "add", "198.51.100.1/24", "dev", "periph0"],
                timeout: 10
            )
            try await command("ip", ["link", "set", "periph0", "up"], timeout: 10)
            try await command(
                "ip",
                [
                    "netns", "exec", "peripheral", "ip", "addr", "add", "198.51.100.2/24", "dev",
                    "cable0",
                ],
                timeout: 10
            )
            try await command(
                "ip",
                ["netns", "exec", "peripheral", "ip", "link", "set", "cable0", "up"],
                timeout: 10
            )
        }

        private mutating func waitForContainerd(
            socket: URL,
            environment: [String: String]
        ) async throws {
            for _ in 0..<100 {
                let result = try await session.run(
                    executable: "ctr",
                    arguments: ["--address", socket.path, "version"],
                    environment: environment,
                    timeoutSeconds: 2,
                    recording: .privateCommand
                )
                if result.status.isSuccess { return }
                try await Task.sleep(for: .milliseconds(50))
            }
            throw ValidationError("containerd did not become ready")
        }

        private mutating func stopContainerd() async throws {
            guard let containerd else { return }
            try await containerd.cleanup()
            let stdout = String(decoding: try await containerd.stdoutSnapshot(), as: UTF8.self)
            let stderr = String(decoding: try await containerd.stderrSnapshot(), as: UTF8.self)
            transcript += "\n--- containerd stdout ---\n" + stdout
            transcript += "\n--- containerd stderr ---\n" + stderr
            self.containerd = nil
        }

        private mutating func command(
            _ executable: String,
            _ arguments: [String],
            timeout: Int,
            environment: [String: String]? = nil
        ) async throws {
            let result = try await session.run(
                executable: executable,
                arguments: arguments,
                environment: environment ?? self.environment,
                timeoutSeconds: timeout
            )
            transcript += "$ \(executable) \(arguments.joined(separator: " "))\n"
            transcript += result.stdout + result.stderr
            guard result.status.isSuccess, !result.timedOut else {
                throw ValidationError(
                    "\(executable) failed: \(result.stderr.trimmingCharacters(in: .whitespacesAndNewlines))"
                )
            }
        }

        private mutating func validateTest(_ result: WendyE2EShellResult) throws {
            guard !result.timedOut else { throw ValidationError("Go runtime case timed out") }
            let output = result.stdout + result.stderr
            transcript += "$ \(binary.path) -test.run \(caseName.testSelection)\n" + output
            switch caseName {
            case .normal:
                guard result.status.isSuccess,
                    output.contains("--- PASS: TestROSObserverHostRuntime "),
                    output.contains("ROS_OBSERVER_HOST_RUNTIME_VERIFIED"),
                    output.contains("--- PASS: TestROS2ScopeRuntimeVisibility "),
                    !output.contains("--- SKIP:")
                else { throw ValidationError("normal ROS runtime case did not pass exactly") }
            case .oldLoopback, .failOpenRoutes:
                guard !result.status.isSuccess,
                    result.status.exitCode != 124,
                    result.status.exitCode != 137,
                    output.contains("--- FAIL: TestROS2ScopeRuntimeVisibility "),
                    let marker = caseName.requiredFailure, output.contains(marker)
                else {
                    throw ValidationError(
                        "\(caseName.rawValue) did not reach its expected DDS assertion"
                    )
                }
            }
        }

        private mutating func writeResult(_ code: Int) throws {
            struct Result: Encodable {
                let status = "passed"
                let test_exit_code: Int
                let negative_control: Bool
                let `case`: String
            }
            try write(
                Result(
                    test_exit_code: code,
                    negative_control: caseName != .normal,
                    case: caseName.rawValue
                ),
                to: prepared.appendingPathComponent(caseName.rawValue + "-result.json")
            )
        }

        private mutating func writeTranscript() throws {
            try write(transcript, to: prepared.appendingPathComponent(caseName.rawValue + ".log"))
            FileHandle.standardOutput.write(Data(transcript.utf8))
        }

        private func write<Value: Encodable>(_ value: Value, to url: URL) throws {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            var data = try encoder.encode(value)
            data.append(0x0A)
            try data.write(to: url, options: .atomic)
        }

        private func imageName(_ manifest: ROSScopeRuntimePreparation.Manifest) throws -> String {
            guard !manifest.image.isEmpty else {
                throw ValidationError("prepared image name missing")
            }
            return manifest.image
        }

    }

    private enum ROSNamespaceIdentity {
        static func read(_ kinds: [String]) throws -> [String: String] {
            var links: [String: String] = [:]
            for kind in kinds {
                do {
                    links[kind] = try FileManager.default.destinationOfSymbolicLink(
                        atPath: "/proc/self/ns/\(kind)"
                    )
                } catch {
                    throw ValidationError("could not read \(kind) namespace")
                }
            }
            return links
        }
    }

    private final class ROSRuntimeSignalCancellation: @unchecked Sendable {
        private var sources: [any DispatchSourceSignal] = []
        private let restoreHandlers: () -> Void
        private var restored = false
        private var pending = false
        private var operation: Task<Void, any Error>?
        private let lock = NSLock()

        init() {
            let oldInterrupt = signal(SIGINT, SIG_IGN)
            let oldTermination = signal(SIGTERM, SIG_IGN)
            let oldHangup = signal(SIGHUP, SIG_IGN)
            restoreHandlers = {
                signal(SIGINT, oldInterrupt)
                signal(SIGTERM, oldTermination)
                signal(SIGHUP, oldHangup)
            }
            sources = [SIGINT, SIGTERM, SIGHUP].map { number in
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
