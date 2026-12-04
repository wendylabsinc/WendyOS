#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    /// A test-owned production Agent in the explicitly disposable guest. Lifecycle
    /// supervision belongs to WendyE2ELiveProcess; this fixture owns only product
    /// configuration, public readiness and the existing per-PID native receipts.
    actor AuthModesOwnedAgent {
        nonisolated let root: URL
        nonisolated let config: URL
        nonisolated let address: String
        nonisolated let binary: URL
        private let cli: WendyE2ESession
        private let artifacts: URL
        private let native: String?
        private let legacy: Bool
        private let containerdAddress: String?
        private let registryAddress: String?
        private let lanScope: AuthModesLANFixture.Scope?
        private var child: WendyE2ELiveProcess?
        private var binaryHash = ""
        private var records: [Receipt] = []

        enum Failure: Error {
            case invalidFixture, noPortPair, notReady, unexpectedExit, missingCounters,
                binaryMismatch
        }

        struct Receipt: Codable {
            let participant: String
            let ordinal: Int
            let sha256: String
            let startTicks: UInt64
            let registeredNs: Int64
            var reapedNs: Int64?
            var exitStatus: Int32?
            var terminationSignal: Int32?
            var awaitedProductRestart = false
            let pid: Int32
            let launcherPID: Int32
            let binarySHA256: String
            var exit: Int32?
            var forcedCleanup = false
            var reaped = false
            var nativeCounters: [String] = []
            var metadataHashes: [String] = []
            var logs: [String] = []
            let coverageRequested: Bool
        }

        init(
            cli: WendyE2ESession,
            artifacts: URL,
            binary: URL? = nil,
            legacy: Bool = false,
            containerdAddress: String? = nil,
            registryAddress: String? = nil,
            lanScope: AuthModesLANFixture.Scope? = nil
        ) throws {
            guard geteuid() != 0, cli.machine.isLocal,
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                    == "true"
            else { throw Failure.invalidFixture }
            self.cli = cli
            self.artifacts = artifacts
            self.legacy = legacy
            self.containerdAddress = containerdAddress
            self.registryAddress = registryAddress
            self.lanScope = lanScope
            try lanScope?.requireAgent()
            try FileManager.default.createDirectory(
                at: artifacts,
                withIntermediateDirectories: true
            )
            self.native = legacy ? nil : cli.env["GOCOVERDIR"]
            self.binary =
                binary
                ?? URL(
                    fileURLWithPath: (WendyE2EEnvironment.agentBinDirectory ?? WendyE2EEnvironment
                        .cliBinDirectory ?? AuthModesFixture.root + "/go/bin") + "/wendy-agent"
                )
            guard FileManager.default.isExecutableFile(atPath: self.binary.path) else {
                throw Failure.invalidFixture
            }
            self.root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "auth-modes-owned-agent-" + UUID().uuidString
            )
            self.config = root.appendingPathComponent("agent-config")
            self.address = "\(lanScope?.agentIP ?? "127.0.0.1"):\(try Self.portPair())"
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            do {
                for name in [
                    "agent-config", "agent-home", "telemetry", "episodes", "xdg-config", "xdg-data",
                ] {
                    try FileManager.default.createDirectory(
                        at: root.appendingPathComponent(name),
                        withIntermediateDirectories: false,
                        attributes: [.posixPermissions: 0o700]
                    )
                }
                try Data((lanScope == nil ? "local\n" : "network\n").utf8).write(
                    to: config.appendingPathComponent("network-access")
                )
            } catch {
                try FileManager.default.removeItem(at: root)
                throw error
            }
        }

        func withCleanup(_ body: @Sendable (AuthModesOwnedAgent) async throws -> Void) async throws
        {
            var failure: (any Error)?
            do { try await body(self) } catch { failure = error }
            do { try await finish() } catch {
                if failure == nil {
                    failure = error
                } else {
                    Issue.record(error, "Agent cleanup also failed")
                }
            }
            if child == nil {
                do { try FileManager.default.removeItem(at: root) } catch {
                    if failure == nil {
                        failure = error
                    } else {
                        Issue.record(error, "Private Agent state removal also failed")
                    }
                }
            }
            struct Cleanup: Encodable {
                let temporaryRootRemoved, allAgentsReaped: Bool
                let AgentProcessCount: Int
            }
            try JSONEncoder().encode(
                Cleanup(
                    temporaryRootRemoved: !FileManager.default.fileExists(atPath: root.path),
                    allAgentsReaped: child == nil && records.allSatisfy(\.reaped),
                    AgentProcessCount: records.count
                )
            ).write(
                to: artifacts.appendingPathComponent("auth-modes-agent-cleanup.json"),
                options: .atomic
            )
            if let failure { throw failure }
        }

        func start(expectedHash: String? = nil) async throws {
            guard child == nil else { throw Failure.invalidFixture }
            let hashed = try await cli.run(
                executable: "/usr/bin/sha256sum",
                arguments: [binary.path],
                timeoutSeconds: 20,
                recording: .privateCommand
            )
            try AuthModesDirectCLI.requirePublic(Data(hashed.stdout.utf8), Data(hashed.stderr.utf8))
            try hashed.requireSuccess()
            try #require(!hashed.timedOut && hashed.stderr.isEmpty)
            binaryHash = try #require(hashed.stdout.split(whereSeparator: \.isWhitespace).first)
                .description
            try #require(binaryHash.count == 64 && binaryHash.allSatisfy(\.isHexDigit))
            if let expectedHash {
                guard binaryHash == expectedHash else { throw Failure.binaryMismatch }
            }
            if native != nil {
                let source =
                    try JSONSerialization.jsonObject(
                        with: Data(
                            contentsOf: URL(
                                fileURLWithPath: try #require(WendyE2EEnvironment.runDirectory)
                            ).appendingPathComponent("coverage/source.json")
                        )
                    ) as? [String: Any]
                let binaries = source?["binaries"] as? [String: [String: Any]]
                guard binaries?["wendy-agent"]?["sha256"] as? String == binaryHash else {
                    throw Failure.binaryMismatch
                }
            }
            var environment = [
                "PATH": ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin",
                "HOME": root.appendingPathComponent("agent-home").path,
                "WENDY_CONFIG_PATH": config.path,
                "XDG_CONFIG_HOME": root.appendingPathComponent("xdg-config").path,
                "XDG_DATA_HOME": root.appendingPathComponent("xdg-data").path,
                "WENDY_DATA_DIR": root.appendingPathComponent("episodes").path,
                "WENDY_TELEMETRY_DIR": root.appendingPathComponent("telemetry").path,
                "WENDY_AGENT_PORT": String(address.split(separator: ":").last!),
                "WENDY_OTEL_PORT": "0", "WENDY_OTEL_HTTP_PORT": "0",
                "WENDY_LOCAL_SOCKET": "off", "WENDY_COLLECT_DMESG": "false",
                "WENDY_CONTAINERD_ADDR": containerdAddress
                    ?? root.appendingPathComponent("unused-containerd.sock").path,
                "WENDY_REGISTRY_ADDR": registryAddress ?? "127.0.0.1:0",
            ]
            if lanScope != nil {
                environment["WENDY_LOCAL_SOCKET"] = "on"
                environment["WENDY_AGENT_SUPERVISOR"] = "1"
            }
            if let native { environment["GOCOVERDIR"] = native }
            let registered = try Self.nowNanoseconds()
            let process = try await cli.startProcess(
                executable: binary.path,
                environment: environment,
                timeoutSeconds: 180,
                terminationGraceSeconds: 3,
                recording: .privateCommand
            )
            child = process  // Retain before any readiness assertion can throw.
            let pid = await process.pid
            let ticks = (try? Self.startTicks(pid)) ?? 0
            records.append(
                Receipt(
                    participant: legacy
                        ? "legacy pre-feature Agent (uninstrumented)"
                        : "fixture-owned production Agent",
                    ordinal: records.count + 1,
                    sha256: binaryHash,
                    startTicks: ticks,
                    registeredNs: registered,
                    pid: pid,
                    launcherPID: pid,
                    binarySHA256: binaryHash,
                    coverageRequested: native != nil
                )
            )
            try saveReceipts()
            guard pid > 1 && ticks > 0 else { throw Failure.invalidFixture }
            let deadline = ContinuousClock.now.advanced(by: .seconds(legacy ? 30 : 15))
            while ContinuousClock.now < deadline {
                let executable = try? FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/\(pid)/exe"
                )
                if executable == binary.resolvingSymlinksInPath().path
                    && Self.ownsListener(
                        pid: pid,
                        port: UInt16(address.split(separator: ":").last!)!
                    )
                {
                    return
                }
                if !FileManager.default.fileExists(atPath: "/proc/\(pid)") {
                    throw Failure.unexpectedExit
                }
                try await Task.sleep(for: .milliseconds(50))
            }
            throw Failure.notReady
        }

        func requireRunning() async throws {
            guard let child, let record = records.last,
                await child.pid == record.pid,
                (try? Self.startTicks(record.pid)) == record.startTicks
            else { throw Failure.unexpectedExit }
        }

        /// Direct exec in the inherited scope: verify the actual executable and
        /// lifetime before using its PID for socket/remote-contact observations.
        func actualPID() async throws -> Int32 {
            try await requireRunning()
            let pid = try #require(records.last?.pid)
            let actual = try FileManager.default.destinationOfSymbolicLink(
                atPath: "/proc/\(pid)/exe"
            )
            try #require(actual == binary.resolvingSymlinksInPath().path)
            if let lanScope {
                let net = try FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/\(pid)/ns/net"
                )
                let mount = try FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/\(pid)/ns/mnt"
                )
                try #require(
                    net == lanScope.agentNetworkNamespace && mount == lanScope.agentMountNamespace
                )
            }
            return pid
        }

        func observedPIDs() -> [Int32] { records.map(\.pid) }

        /// Independent backend proof before delivery: the exact IPv4 loopback
        /// registry listener belongs to this live, identity-qualified Agent PID.
        func requireRegistryListener() async throws {
            try await requireRunning()
            guard let child else { throw Failure.unexpectedExit }
            let pid = await child.pid
            try #require(
                Self.ownsListener(pid: pid, port: 5000, ipv4: "0100007F"),
                "The exact loopback registry socket must belong to this Agent"
            )
            print("Auth registry listener: address=127.0.0.1:5000, AgentPID=\(pid)")
        }

        func restartAfterMutation() async throws {
            try await finish(awaitingRestart: true)
            try await start()
        }

        func finish(awaitingRestart: Bool = false) async throws {
            guard let process = child else { return }
            let pid = await process.pid
            do {
                if !awaitingRestart {
                    if FileManager.default.fileExists(atPath: "/proc/\(pid)") {
                        guard try Self.startTicks(pid) == records[records.count - 1].startTicks
                        else { throw Failure.binaryMismatch }
                    }
                    do {
                        try await process.signal(SIGTERM, deadline: .now.advanced(by: .seconds(3)))
                    } catch WendyE2ELiveProcessError.alreadyExited {}
                }
                let exit = try await process.wait(deadline: .now.advanced(by: .seconds(15)))
                records[records.count - 1].exit = exit.code
                records[records.count - 1].exitStatus = exit.code
                records[records.count - 1].terminationSignal = exit.signal
                records[records.count - 1].awaitedProductRestart = awaitingRestart
                records[records.count - 1].reapedNs = try Self.nowNanoseconds()
                let stdout = Data(try await process.stdoutSnapshot())
                let stderr = Data(try await process.stderrSnapshot())
                try await process.cleanup()
                child = nil
                records[records.count - 1].reaped = true
                records[records.count - 1].forcedCleanup = exit.timedOut
                try saveReceipts()
                try AuthModesDirectCLI.requirePublic(stdout, stderr)
                guard exit.isSuccess else { throw Failure.unexpectedExit }
                // No acceptance assertion requires raw Agent stdio. Keep it private
                // even after the key-material guard; receipts retain only approved
                // PID/binary/lifetime/exit diagnostics. Viewer event proof uses the
                // authenticated CLI and keeps only its required public fields.
                if let native {
                    let files = try FileManager.default.contentsOfDirectory(atPath: native)
                    let capture = try AuthModesAgentLifetime.counter(
                        files: files,
                        pid: pid,
                        startTicks: records[records.count - 1].startTicks,
                        registeredNs: records[records.count - 1].registeredNs,
                        reapedNs: try #require(records[records.count - 1].reapedNs)
                    )
                    let counters = [capture.file]
                    let metadata = [capture.metadata]
                    for name in counters + metadata.map({ "covmeta." + $0 }) {
                        let file = URL(fileURLWithPath: native).appendingPathComponent(name)
                        let values = try file.resourceValues(forKeys: [
                            .isRegularFileKey, .isSymbolicLinkKey,
                        ])
                        guard values.isRegularFile == true && values.isSymbolicLink == false else {
                            throw Failure.missingCounters
                        }
                    }
                    records[records.count - 1].nativeCounters = counters
                    records[records.count - 1].metadataHashes = metadata
                    try saveReceipts()
                }
                try saveReceipts()
            } catch {
                if child != nil {
                    do { try await process.cleanup() } catch {
                        Issue.record(error, "Owned Agent process cleanup failed")
                    }
                    let reaped = !FileManager.default.fileExists(atPath: "/proc/\(pid)")
                    records[records.count - 1].reaped = reaped
                    if reaped { records[records.count - 1].reapedNs = try? Self.nowNanoseconds() }
                    records[records.count - 1].forcedCleanup = true
                    if reaped { child = nil }
                    do { try saveReceipts() } catch {
                        Issue.record(error, "Agent failure receipt could not be saved")
                    }
                }
                throw error
            }
        }

        /// Inspect startup diagnostics privately. Never persist raw Agent streams;
        /// only the required protective-state observations reach the scenario.
        func requireUnusableStoreDiagnostic(_ detail: String) async throws {
            try await requireRunning()
            let process = try #require(child)
            let stderr = Data(try await process.stderrSnapshot())
            try AuthModesDirectCLI.requirePublic(Data(), stderr)
            let text = String(decoding: stderr, as: UTF8.self)
            for fragment in [
                "device access file is unusable", "Closed with no trusted key", detail,
            ] {
                let observed = text.range(of: fragment) != nil
                try #require(observed, "Expected the protective Closed startup diagnostic")
            }
        }

        /// Persist only the actual installation error's approved path/reason,
        /// rather than any raw Agent log line or unrelated structured fields.
        func requireSeedInstallationWriteError() async throws -> String {
            try await requireUnusableStoreDiagnostic("installing trusted keys:")
            let process = try #require(child)
            let bytes = Data(try await process.stderrSnapshot())
            try AuthModesDirectCLI.requirePublic(Data(), bytes)
            let text = String(decoding: bytes, as: UTF8.self)
            let pattern =
                "installing trusted keys: open "
                + NSRegularExpression.escapedPattern(for: config.path)
                + #"/\.pem-tmp-[0-9]+: permission denied"#
            let expression = try NSRegularExpression(pattern: pattern)
            let observed = Set(
                expression.matches(in: text, range: NSRange(text.startIndex..., in: text))
                    .compactMap { match -> String? in
                        guard let range = Range(match.range, in: text) else { return nil }
                        return String(text[range])
                    }
            )
            try #require(
                observed.count == 1,
                "Expected one installation-specific write error for this private destination"
            )
            return try #require(observed.first)
        }

        private func saveReceipts() throws {
            let name =
                legacy
                ? "auth-modes-legacy-agent-processes.json" : "auth-modes-agent-processes.json"
            try JSONEncoder().encode(records).write(
                to: artifacts.appendingPathComponent(name),
                options: .atomic
            )
        }

        private static func nowNanoseconds() throws -> Int64 {
            var value = timespec()
            guard clock_gettime(CLOCK_REALTIME, &value) == 0 else { throw Failure.invalidFixture }
            return Int64(value.tv_sec) * 1_000_000_000 + Int64(value.tv_nsec)
        }

        private static func startTicks(_ pid: Int32) throws -> UInt64 {
            let stat = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
            guard let end = stat.lastIndex(of: ")") else { throw Failure.invalidFixture }
            let fields = stat[stat.index(after: end)...].split(whereSeparator: \.isWhitespace)
            guard fields.count > 19, let ticks = UInt64(fields[19]), ticks > 0 else {
                throw Failure.invalidFixture
            }
            return ticks
        }

        private static func ownsListener(pid: Int32, port: UInt16, ipv4: String? = nil) -> Bool {
            guard
                let names = try? FileManager.default.contentsOfDirectory(atPath: "/proc/\(pid)/fd")
            else { return false }
            let sockets = Set(
                names.compactMap {
                    try? FileManager.default.destinationOfSymbolicLink(
                        atPath: "/proc/\(pid)/fd/" + $0
                    )
                }
            )
            // Network policy binds ::; local policy binds IPv4 loopback. An
            // explicit IPv4 registry check must never accept an IPv6 listener.
            let tables = ipv4 == nil ? ["tcp", "tcp6"] : ["tcp"]
            return tables.contains { name in
                guard
                    let table = try? String(
                        contentsOfFile: "/proc/\(pid)/net/" + name,
                        encoding: .utf8
                    )
                else { return false }
                return table.split(separator: "\n").dropFirst().contains { line in
                    let fields = line.split(whereSeparator: \.isWhitespace)
                    guard fields.count > 9, fields[3] == "0A",
                        let local = fields[1].split(separator: ":").last,
                        UInt16(local, radix: 16) == port
                    else { return false }
                    if let ipv4, fields[1].split(separator: ":").first != Substring(ipv4) {
                        return false
                    }
                    return sockets.contains("socket:[\(fields[9])]")
                }
            }
        }

        static func portPair() throws -> UInt16 {
            for _ in 0..<50 {
                let first = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                guard first >= 0 else { throw Failure.noPortPair }
                defer { _ = Glibc.close(first) }
                var address = sockaddr_in()
                address.sin_family = sa_family_t(AF_INET)
                _ = inet_pton(AF_INET, "127.0.0.1", &address.sin_addr)
                let bound = withUnsafePointer(to: &address) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        Glibc.bind(first, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                guard bound == 0 else { continue }
                var length = socklen_t(MemoryLayout<sockaddr_in>.size)
                _ = withUnsafeMutablePointer(to: &address) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        getsockname(first, $0, &length)
                    }
                }
                let port = UInt16(bigEndian: address.sin_port)
                guard port < UInt16.max else { continue }
                let second = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                guard second >= 0 else { throw Failure.noPortPair }
                defer { _ = Glibc.close(second) }
                address.sin_port = (port + 1).bigEndian
                let adjacent = withUnsafePointer(to: &address) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        Glibc.bind(second, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                if adjacent == 0 { return port }
            }
            throw Failure.noPortPair
        }
    }
#endif
