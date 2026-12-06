import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

struct PacketBackendCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "packet-backends",
        abstract: "Run a Go network test in a disposable Linux namespace.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Absolute Go test binary.")
    var binary: String

    @Option(name: .long, help: "Allowed Go test name.")
    var testName = "TestPacketBackendContract"

    @Option(name: .long, help: "Write the captured test output to a new file.")
    var log: String?

    @Option(name: .long, help: "Require this diagnostic when the test is expected to fail.")
    var failureContains: String?

    @Flag(name: .long, help: .hidden)
    var inside = false

    @Option(name: .long, help: .hidden)
    var parentMountNamespace: String?

    @Option(name: .long, help: .hidden)
    var parentNetworkNamespace: String?

    @Option(name: .long, help: .hidden)
    var parentProcessNamespace: String?

    mutating func run() async throws {
        #if os(Linux)
            let root = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
                .standardizedFileURL.resolvingSymlinksInPath()
            if inside {
                try await PacketBackendRunner.runInside(
                    repository: root,
                    binary: binary,
                    testName: testName,
                    parentMountNamespace: parentMountNamespace,
                    parentNetworkNamespace: parentNetworkNamespace,
                    parentProcessNamespace: parentProcessNamespace
                )
                return
            }

            let result = try await PacketBackendRunner.run(
                repository: root,
                binary: binary,
                testName: testName,
                failureContains: failureContains,
                log: log
            )
            if !result.output.isEmpty {
                print(result.output, terminator: result.output.hasSuffix("\n") ? "" : "\n")
            }
            try result.requireExpectedOutcome(testName: testName, failureContains: failureContains)
        #else
            throw ValidationError("Packet backend tests require Linux.")
        #endif
    }
}

struct ROSDiscoveryPolicyCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "ros-discovery-policy",
        abstract: "Verify wired-only automatic ROS discovery and its wireless-path mutation.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "WendyOS repository root.")
    var repository = "."

    @Option(name: .long, help: "New directory for binaries, mutation source, and logs.")
    var output: String

    mutating func run() async throws {
        #if os(Linux)
            try await ROSDiscoveryPolicyRunner.run(
                repository: URL(fileURLWithPath: repository, isDirectory: true),
                output: URL(fileURLWithPath: output, isDirectory: true)
            )
        #else
            throw ValidationError("ROS discovery policy tests require Linux.")
        #endif
    }
}

enum PacketBackendTestContract {
    static let allowedTestNames: Set<String> = [
        "TestPacketBackendContract",
        "TestDuplicateCarrierPreservesLiveRoute",
        "TestAutomaticROSDiscoveryNeverUsesWirelessPath",
        "TestNormalNativeTLSListenerAttachmentAndDrain",
        "TestNormalNativeTLSLANDialsLitePeer",
    ]

    static func requiredPassMarkers(for testName: String) -> [String] {
        switch testName {
        case "TestPacketBackendContract":
            [
                "--- PASS: TestPacketBackendContract ",
                "--- PASS: TestPacketBackendContract/userspace ",
                "--- PASS: TestPacketBackendContract/kernel ",
            ]
        case "TestAutomaticROSDiscoveryNeverUsesWirelessPath":
            [
                "--- PASS: TestAutomaticROSDiscoveryNeverUsesWirelessPath ",
                "--- PASS: TestAutomaticROSDiscoveryNeverUsesWirelessPath/explicit-wireless-control ",
                "--- PASS: TestAutomaticROSDiscoveryNeverUsesWirelessPath/automatic-wired-and-wireless ",
                "--- PASS: TestAutomaticROSDiscoveryNeverUsesWirelessPath/automatic-wireless-only ",
            ]
        case "TestDuplicateCarrierPreservesLiveRoute",
            "TestNormalNativeTLSListenerAttachmentAndDrain",
            "TestNormalNativeTLSLANDialsLitePeer":
            ["--- PASS: \(testName) "]
        default:
            []
        }
    }

    static func requiredFailureMarkers(for testName: String) -> [String] {
        switch testName {
        case "TestAutomaticROSDiscoveryNeverUsesWirelessPath":
            [
                "--- FAIL: TestAutomaticROSDiscoveryNeverUsesWirelessPath/automatic-wired-and-wireless ",
                "--- FAIL: TestAutomaticROSDiscoveryNeverUsesWirelessPath/automatic-wireless-only ",
            ]
        case "TestPacketBackendContract":
            ["--- FAIL: TestPacketBackendContract "]
        case "TestDuplicateCarrierPreservesLiveRoute":
            ["--- FAIL: TestDuplicateCarrierPreservesLiveRoute "]
        case "TestNormalNativeTLSListenerAttachmentAndDrain",
            "TestNormalNativeTLSLANDialsLitePeer":
            ["--- FAIL: \(testName) "]
        default:
            []
        }
    }

    static func validate(
        succeeds: Bool,
        timedOut: Bool,
        output: String,
        testName: String,
        failureContains: String?
    ) throws {
        guard allowedTestNames.contains(testName) else {
            throw ValidationError("Unsupported isolated network test \(testName).")
        }
        let lines = output.split(separator: "\n", omittingEmptySubsequences: false)
        guard !output.contains("E2E command timed out after") else {
            throw ValidationError("\(testName) timed out inside its owned process scope.")
        }
        guard !lines.contains(where: { $0.hasPrefix("--- SKIP:") }) else {
            throw ValidationError("\(testName) skipped an isolated network test.")
        }

        if let failureContains {
            guard !failureContains.isEmpty else {
                throw ValidationError("Expected failure diagnostic must not be empty.")
            }
            guard !succeeds, !timedOut else {
                throw ValidationError("Expected \(testName) to fail, but it passed or timed out.")
            }
            guard output.contains(failureContains) else {
                throw ValidationError("\(testName) did not produce its expected failure.")
            }
            let markers = requiredFailureMarkers(for: testName)
            guard !markers.isEmpty, markers.allSatisfy({ output.contains($0) }) else {
                throw ValidationError("\(testName) did not fail the expected cases.")
            }
            return
        }

        guard succeeds, !timedOut else {
            throw ValidationError("\(testName) failed or timed out.")
        }
        guard !lines.contains(where: { $0.hasPrefix("--- FAIL:") }) else {
            throw ValidationError("\(testName) reported a failing isolated network test.")
        }
        for marker in requiredPassMarkers(for: testName) where !output.contains(marker) {
            throw ValidationError(
                "\(testName) did not report \(marker.trimmingCharacters(in: .whitespaces))."
            )
        }
        guard !requiredPassMarkers(for: testName).isEmpty else {
            throw ValidationError("\(testName) has no pass-marker contract.")
        }
    }
}

enum PacketBackendTestEnvironment {
    static func make(
        host: [String: String],
        testName: String,
        parentMountNamespace: String,
        parentNetworkNamespace: String,
        parentProcessNamespace: String
    ) -> [String: String] {
        var environment = host
        environment["WENDY_PACKET_BACKEND_NAMESPACE"] = "1"
        environment["WENDY_PACKET_PARENT_mnt"] = parentMountNamespace
        environment["WENDY_PACKET_PARENT_net"] = parentNetworkNamespace
        environment["WENDY_PACKET_PARENT_pid"] = parentProcessNamespace
        if testName == "TestNormalNativeTLSListenerAttachmentAndDrain"
            || testName == "TestNormalNativeTLSLANDialsLitePeer"
        {
            environment["WENDY_LOCALMESH_ISOLATED_TEST"] = "1"
        }
        return environment
    }
}

struct PacketBackendExecutionResult {
    let succeeds: Bool
    let timedOut: Bool
    let output: String

    func requireExpectedOutcome(testName: String, failureContains: String?) throws {
        try PacketBackendTestContract.validate(
            succeeds: succeeds,
            timedOut: timedOut,
            output: output,
            testName: testName,
            failureContains: failureContains
        )
    }
}

#if os(Linux)
    private enum PacketBackendRunner {
        static func run(
            repository: URL,
            binary: String,
            testName: String,
            failureContains: String?,
            log: String?
        ) async throws -> PacketBackendExecutionResult {
            guard PacketBackendTestContract.allowedTestNames.contains(testName) else {
                throw ValidationError("Unsupported isolated network test \(testName).")
            }
            let testBinary = try executableURL(binary)
            let cli = try executableURL(CommandLine.arguments[0])
            let parent = try namespaceIdentities()
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: repository.path
            )
            do {
                let result = try await session.run(
                    executable: "/usr/bin/sudo",
                    arguments: [
                        "-n", "/usr/bin/unshare", "--mount", "--net", "--pid", "--fork",
                        "--propagation", "private", "--mount-proc", cli.path,
                        "packet-backends", "--inside", "--binary", testBinary.path,
                        "--test-name", testName,
                        "--parent-mount-namespace", parent.mount,
                        "--parent-network-namespace", parent.network,
                        "--parent-process-namespace", parent.process,
                    ],
                    timeoutSeconds: 90
                )
                let output = result.stdout + result.stderr
                if let log {
                    try Data(output.utf8).write(
                        to: URL(fileURLWithPath: log),
                        options: .withoutOverwriting
                    )
                }
                try await session.end()
                return PacketBackendExecutionResult(
                    succeeds: result.status.isSuccess,
                    timedOut: result.timedOut,
                    output: output
                )
            } catch {
                try? await session.end()
                throw error
            }
        }

        static func runInside(
            repository: URL,
            binary: String,
            testName: String,
            parentMountNamespace: String?,
            parentNetworkNamespace: String?,
            parentProcessNamespace: String?
        ) async throws {
            guard geteuid() == 0 else {
                throw ValidationError("Isolated network child is not root.")
            }
            guard PacketBackendTestContract.allowedTestNames.contains(testName) else {
                throw ValidationError("Unsupported isolated network test \(testName).")
            }
            guard
                let parentMountNamespace,
                let parentNetworkNamespace,
                let parentProcessNamespace
            else { throw ValidationError("Parent namespace identities are required.") }
            let testBinary = try executableURL(binary)
            let current = try namespaceIdentities()
            guard current.mount != parentMountNamespace,
                current.network != parentNetworkNamespace,
                current.process != parentProcessNamespace
            else { throw ValidationError("The test did not enter all three private namespaces.") }

            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: repository.path
            )
            do {
                try await runRequired(
                    session,
                    "/usr/bin/mount",
                    ["--make-rprivate", "/"],
                    name: "make mount propagation private"
                )
                try await runRequired(
                    session,
                    "/usr/bin/mount",
                    ["-t", "tmpfs", "tmpfs", "/run"],
                    name: "mount private runtime directory"
                )
                try await runRequired(
                    session,
                    "/usr/bin/mount",
                    ["-t", "sysfs", "-o", "ro,nosuid,nodev,noexec", "sysfs", "/sys"],
                    name: "mount read-only sysfs"
                )
                try await runRequired(
                    session,
                    "/usr/sbin/ip",
                    ["link", "set", "lo", "up"],
                    name: "bring loopback up"
                )

                let environment = PacketBackendTestEnvironment.make(
                    host: ProcessInfo.processInfo.environment,
                    testName: testName,
                    parentMountNamespace: parentMountNamespace,
                    parentNetworkNamespace: parentNetworkNamespace,
                    parentProcessNamespace: parentProcessNamespace
                )
                let result = try await session.run(
                    executable: testBinary.path,
                    arguments: [
                        "-test.run", "^\(testName)$", "-test.v", "-test.count=1",
                        "-test.timeout=60s",
                    ],
                    environment: environment,
                    timeoutSeconds: 70
                )
                FileHandle.standardOutput.write(Data(result.stdout.utf8))
                FileHandle.standardError.write(Data(result.stderr.utf8))
                try await session.end()
                guard result.status.isSuccess, !result.timedOut else {
                    throw ExitCode.failure
                }
            } catch {
                try? await session.end()
                throw error
            }
        }

        private static func runRequired(
            _ session: WendyE2ESession,
            _ executable: String,
            _ arguments: [String],
            name: String
        ) async throws {
            let result = try await session.run(
                executable: executable,
                arguments: arguments,
                timeoutSeconds: 10
            )
            guard result.status.isSuccess, !result.timedOut else {
                let diagnostics = result.stdout + result.stderr
                throw ValidationError("Could not \(name): \(diagnostics)")
            }
        }

        private static func executableURL(_ path: String) throws -> URL {
            let url = URL(fileURLWithPath: path).standardizedFileURL.resolvingSymlinksInPath()
            guard url.path.hasPrefix("/"), FileManager.default.isExecutableFile(atPath: url.path)
            else { throw ValidationError("Expected an executable file at \(path).") }
            return url
        }

        private static func namespaceIdentities() throws -> (
            mount: String, network: String, process: String
        ) {
            func identity(_ name: String) throws -> String {
                try FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/self/ns/\(name)"
                )
            }
            return (try identity("mnt"), try identity("net"), try identity("pid"))
        }
    }

    private enum ROSDiscoveryPolicyRunner {
        private static let testName = "TestAutomaticROSDiscoveryNeverUsesWirelessPath"
        private static let needle = " || IsWirelessInterface(iface.Name)"

        static func run(repository: URL, output: URL) async throws {
            let root = repository.standardizedFileURL.resolvingSymlinksInPath()
            let destination = output.standardizedFileURL
            guard destination.path.hasPrefix("/"),
                !FileManager.default.fileExists(atPath: destination.path)
            else { throw ValidationError("Output must be a new absolute directory.") }
            try FileManager.default.createDirectory(
                at: destination,
                withIntermediateDirectories: false
            )

            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            do {
                let normalBinary = destination.appendingPathComponent("discovery.test")
                try await compile(
                    session,
                    arguments: [
                        "test", "-race", "-c", "-o", normalBinary.path,
                        "./go/internal/agent/hoststats/rosbattery",
                    ],
                    name: "compile normal ROS discovery test"
                )
                let normal = try await PacketBackendRunner.run(
                    repository: root,
                    binary: normalBinary.path,
                    testName: testName,
                    failureContains: nil,
                    log: destination.appendingPathComponent("normal.log").path
                )
                try normal.requireExpectedOutcome(testName: testName, failureContains: nil)
                print(normal.output, terminator: normal.output.hasSuffix("\n") ? "" : "\n")

                let source = root.appendingPathComponent("go/internal/rtps/interfaces.go")
                let original = try String(contentsOf: source, encoding: .utf8)
                guard original.components(separatedBy: needle).count == 2 else {
                    throw ValidationError("ROS wireless-policy source marker was not unique.")
                }
                let mutation = original.replacingOccurrences(of: needle, with: "")
                let mutatedSource = destination.appendingPathComponent("wireless-allowed.go")
                try Data(mutation.utf8).write(to: mutatedSource, options: .withoutOverwriting)
                let overlay = destination.appendingPathComponent("wireless-allowed.json")
                let overlayData = try JSONSerialization.data(
                    withJSONObject: ["Replace": [source.path: mutatedSource.path]],
                    options: [.sortedKeys]
                )
                try (overlayData + Data("\n".utf8)).write(to: overlay, options: .withoutOverwriting)

                let mutationBinary = destination.appendingPathComponent("wireless-allowed.test")
                try await compile(
                    session,
                    arguments: [
                        "test", "-race", "-overlay=\(overlay.path)", "-c", "-o",
                        mutationBinary.path, "./go/internal/agent/hoststats/rosbattery",
                    ],
                    name: "compile wireless-policy mutation"
                )
                let result = try await PacketBackendRunner.run(
                    repository: root,
                    binary: mutationBinary.path,
                    testName: testName,
                    failureContains: "automatic discovery emitted RTPS on wireless path",
                    log: destination.appendingPathComponent("mutation.log").path
                )
                try result.requireExpectedOutcome(
                    testName: testName,
                    failureContains: "automatic discovery emitted RTPS on wireless path"
                )
                print(result.output, terminator: result.output.hasSuffix("\n") ? "" : "\n")
                try await session.end()
            } catch {
                try? await session.end()
                throw error
            }
        }

        private static func compile(
            _ session: WendyE2ESession,
            arguments: [String],
            name: String
        ) async throws {
            let result = try await session.run(
                executable: "go",
                arguments: arguments,
                timeoutSeconds: 600
            )
            let output = result.stdout + result.stderr
            if !output.isEmpty { print(output, terminator: output.hasSuffix("\n") ? "" : "\n") }
            guard result.status.isSuccess, !result.timedOut else {
                throw ValidationError("Could not \(name).")
            }
        }
    }
#endif
