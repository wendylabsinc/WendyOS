import Foundation
import Testing
import WendyE2ETesting

/// Owns and reaps both Agent lifetimes. Each exec gate waits for its durable PID receipt.
actor AgentLifecycleFixture {
    private let binaryUpdate: Bool

    init(binaryUpdate: Bool = false) { self.binaryUpdate = binaryUpdate }

    private let files = FileManager.default
    private var state: URL?
    private var process: Process?
    private var executable: URL?
    private var signalIdentity: URL?
    private var receipt: URL?
    private var life: [String: Any] = [:]
    private var log: URL?
    private var nextOrdinal = 1

    private func check(_ cli: WendyE2ESession, _ args: [String]) async throws -> String {
        let repo = try #require(WendyE2EEnvironment.cliRepoDirectory)
        let python = ProcessInfo.processInfo.environment["VIRTUAL_ENV"].map { $0 + "/bin/python3" } ?? "python3"
        let command = [python, "-IB", repo + "/swift/Scripts/Fixtures/agent-lifecycle/check.py"] + args
        return try await cli.sh(command.map { "'" + $0.replacingOccurrences(of: "'", with: "'\\''") + "'" }.joined(separator: " ")) {
            try $0.requireSuccess()
            return $0.normalizedStdout.trimmingCharacters(in: .newlines)
        }
    }

    struct OccupiedEndpoint: Error, Equatable { let port: Int }

    func requireClosedEndpoints(_ cli: WendyE2ESession) async throws {
        for port in [50051, 50052] {
            let result = try await cli.run(
                executable: "/usr/bin/env", arguments: ["ss", "-Hltnp", "sport = :\(port)"],
                timeoutSeconds: 3
            )
            try result.requireSuccess()
            guard result.stdout.isEmpty else { throw OccupiedEndpoint(port: port) }
        }
    }

    static func privateNamespace(_ kind: String, current: String, outer: String) -> Bool {
        let pattern = "^" + kind + #":\[[1-9][0-9]*\]$"#
        return current != outer
            && current.range(of: pattern, options: .regularExpression) == current.startIndex..<current.endIndex
            && outer.range(of: pattern, options: .regularExpression) == outer.startIndex..<outer.endIndex
    }

    func requireIsolation(_ cli: WendyE2ESession) async throws {
        #if os(Linux)
            let hostname = try String(contentsOfFile: "/proc/sys/kernel/hostname", encoding: .utf8)
            try #require(hostname == "wendy-e2e-lifecycle\n")
            try #require(binaryUpdate || geteuid() != 0)
            let interfaces = try files.contentsOfDirectory(atPath: "/sys/class/net")
            try #require(interfaces == ["lo"])
            for kind in ["pid", "mnt", "net", "uts"] {
                let current = try files.destinationOfSymbolicLink(atPath: "/proc/self/ns/" + kind)
                let outer = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_OUTER_" + kind.uppercased()])
                try #require(Self.privateNamespace(kind, current: current, outer: outer), "Missing private \(kind) namespace")
            }
            try await requireClosedEndpoints(cli)
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    func prepare(_ cli: WendyE2ESession) async throws {
        if binaryUpdate {
            try #require(managedHTTPAppTestsEnabled && !httpAppTestsEnabled)
            try #require(!CloudReferenceFixture.enabled && !CloudReferenceFixture.lanEnabled)
            try #require(WendyE2EEnvironment.deviceAddress == HTTPAppFixture.managedSelector)
            try #require(WendyE2EEnvironment.isolation == .perTest)
            try #require(WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal)
            try #require((ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] ?? "").isEmpty)
        }
        try await requireIsolation(cli)
        if binaryUpdate {
            #if os(Linux)
                let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
                let result = try await cli.run(
                    executable: tool.path, arguments: ["managed-agent", "preflight"], timeoutSeconds: 5
                )
                try result.requireSuccess()
            #else
                throw CocoaError(.featureUnsupported)
            #endif
        }
        let home = try #require(cli.env["HOME"])
        let dir = URL(fileURLWithPath: home).appendingPathComponent("agent-state")
        try files.createDirectory(at: dir, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        state = dir
        for name in ["home", "tmp", "episodes", "telemetry"] {
            try files.createDirectory(at: dir.appendingPathComponent(name), withIntermediateDirectories: false)
        }
    }

    private func artifact(_ relative: String) throws -> URL {
        URL(fileURLWithPath: try #require(WendyE2EEnvironment.runDirectory))
            .appendingPathComponent("coverage/" + relative + "/wendy-agent")
    }

    func start(_ cli: WendyE2ESession) async throws {
        try await requireClosedEndpoints(cli)
        try await launch(cli)
        try await observe(cli)
    }

    private func launch(_ cli: WendyE2ESession) async throws {
        let state = try #require(state)
        let dir = URL(fileURLWithPath: try #require(cli.env["GOCOVERDIR"]))
        let attempt = URL(fileURLWithPath: try #require(WendyE2EEnvironment.runDirectory))
        let current = try String(contentsOf: attempt.appendingPathComponent("coverage/current-test.txt"), encoding: .utf8)
        try #require(dir.path == current + "/coverage/go" && process == nil && (1...2).contains(nextOrdinal))
        let original = try artifact("bin")
        let bin = binaryUpdate ? state.appendingPathComponent("wendy-agent") : original
        if binaryUpdate && nextOrdinal == 1 {
            try files.copyItem(at: original, to: bin)
            // Preserve the installed inode for identity-safe cleanup after the atomic rename.
            let prior = state.appendingPathComponent("original-inode")
            try files.linkItem(at: bin, to: prior)
            signalIdentity = prior
        } else {
            signalIdentity = bin
        }
        let child = Process()
        let gate = Pipe()
        let parent = dir.deletingLastPathComponent()
        let receipt = parent.appendingPathComponent("agent-\(nextOrdinal).json")
        let log = parent.appendingPathComponent("agent-\(nextOrdinal).log")
        try Data().write(to: log, options: .withoutOverwriting)
        let stream = try FileHandle(forWritingTo: log)
        defer { try? stream.close() }
        child.executableURL = URL(fileURLWithPath: "/bin/sh")
        if binaryUpdate {
            let expected = try artifact(nextOrdinal == 1 ? "bin" : "update")
            try #require(files.contentsEqual(atPath: bin.path, andPath: expected.path))
        }
        child.arguments = ["-c", #"IFS= read -r go && test "$go" = exec && exec "$1""#, "agent-gate", bin.path]
        child.standardInput = gate
        child.standardOutput = stream
        child.standardError = stream
        child.currentDirectoryURL = state
        child.environment = [
            "HOME": state.appendingPathComponent("home").path, "PATH": "/usr/local/bin:/usr/bin:/bin",
            "TMPDIR": state.appendingPathComponent("tmp").path, "WENDY_CONFIG_PATH": state.path,
            "WENDY_DATA_DIR": state.appendingPathComponent("episodes").path,
            "WENDY_TELEMETRY_DIR": state.appendingPathComponent("telemetry").path,
            "XDG_CONFIG_HOME": state.appendingPathComponent("xdg-config").path,
            "XDG_DATA_HOME": state.appendingPathComponent("xdg-data").path,
            "WENDY_AGENT_PORT": "50051", "WENDY_OTEL_PORT": "0", "WENDY_OTEL_HTTP_PORT": "0",
            "WENDY_REGISTRY_ADDR": "127.0.0.1:0", "GOCOVERDIR": dir.path,
        ]
        try child.run()
        executable = bin
        process = child
        life = [:]
        self.log = log
        self.receipt = receipt
        defer { try? gate.fileHandleForWriting.close() }
        let pid = child.processIdentifier
        let stat = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
        let end = try #require(stat.lastIndex(of: ")"))
        let fields = stat[stat.index(after: end)...].split(separator: " ")
        try #require(fields.count > 19)
        let ticks = try #require(UInt64(fields[19]))
        life = ["ordinal": nextOrdinal, "pid": Int(pid), "startTicks": ticks,
                "registeredNs": Self.now, "reaped": false]
        try JSONSerialization.data(withJSONObject: life).write(to: receipt, options: .withoutOverwriting)
        try gate.fileHandleForWriting.write(contentsOf: Data("exec\n".utf8))
        // Wait for exec before asking the independent observer to identify the endpoint.
        let deadline = ContinuousClock.now + .seconds(3)
        while (try? files.destinationOfSymbolicLink(atPath: "/proc/\(pid)/exe")) != bin.path {
            try #require(child.isRunning && ContinuousClock.now < deadline)
            try await Task.sleep(for: .milliseconds(25))
        }
    }

    private func observe(_ cli: WendyE2ESession) async throws {
        let bin = try #require(executable)
        let state = try #require(state)
        let pid = try #require(process).processIdentifier
        let expected = try artifact(binaryUpdate && nextOrdinal == 2 ? "update" : "bin")
        let native = try #require(cli.env["GOCOVERDIR"])
        let observed = try await check(cli, [String(pid), bin.path, state.path, native, expected.path])
        let identity = try #require(try JSONSerialization.jsonObject(with: Data(observed.utf8)) as? [String: Any])
        try #require(identity["pid"] as? Int == Int(pid))
        life["sha256"] = try #require(identity["binarySha256"] as? String)
        try await cli.sh("timeout 10 wendy --device 127.0.0.1:50051 --json device info") { result in
            try result.requireSuccess()
            let info = try #require(try JSONSerialization.jsonObject(with: Data(result.stdout.utf8)) as? [String: Any])
            try #require(info["version"] as? String == "dev")
            try #require(info["os"] as? String == "ubuntu" && info["cpuArchitecture"] as? String == "arm64")
        }
    }

    private static var now: Int64 { Int64(Date().timeIntervalSince1970 * 1_000_000_000) }

    func stop(_ cli: WendyE2ESession) async throws {
        let child = try #require(process)
        let log = try #require(log)
        try #require(child.isRunning && life["sha256"] != nil)
        try await signal("term", child, cli)
        try await wait(child, seconds: 35)
        child.waitUntilExit()
        let reaped = Self.now
        process = nil
        let lines = try String(contentsOf: log, encoding: .utf8).split(separator: "\n").compactMap {
            try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any]
        }
        let messages = lines.compactMap { $0["msg"] as? String }
        try #require(messages.last == "wendy-agent stopped")
        let finished = lines.filter { $0["msg"] as? String == "Agent shutdown finished" }
        try #require(finished.count == 1 && finished[0]["host_shutdown"] as? Bool == false)
        try #require(!messages.contains("RPCs still open after the drain period were cancelled"))
        try #require(!messages.contains("Background tasks did not stop in time; exiting without them"))
        try await requireClosedEndpoints(cli)
        try recordExit(child, at: reaped)
    }

    // Only the update RPC may cause the first exit. Start the installed path once
    // while the invoking CLI waits for its ordinary reconnect and verification.
    private func restartAfterUpload(_ cli: WendyE2ESession) async throws {
        let child = try #require(process)
        try #require(binaryUpdate && nextOrdinal == 1 && life["sha256"] != nil)
        try await wait(child, seconds: 150)
        child.waitUntilExit()
        process = nil
        try recordExit(child, at: Self.now)
        try await launch(cli)
        try #require(process?.processIdentifier != child.processIdentifier)
    }

    func servingTask(
        _ app: HTTPAppFixture,
        on cli: WendyE2ESession
    ) async throws -> ComposeBuildArguments.Process {
        try await ComposeBuildArguments.sentinel(cli, peer: app)
    }

    func uploadAndReconnect(_ cli: WendyE2ESession) async throws {
        let path = try artifact("update").path
        let installLog = try #require(log)
        async let restarted: Void = restartAfterUpload(cli)
        try await cli.sh("timeout 180 wendy --device 127.0.0.1:50051 --json device update --binary " + HTTPAppFixture.quote(path)) { result in
            try result.requireSuccess()
            let json = try #require(try JSONSerialization.jsonObject(with: Data(result.stdout.utf8)) as? [String: String])
            try #require(json["status"] == "success" && json["version"] == "dev")
        }
        try await restarted
        try await observe(cli)
        let lines = try String(contentsOf: installLog, encoding: .utf8).split(separator: "\n")
        let commits = lines.compactMap { try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any] }
            .filter { $0["msg"] as? String == "Agent binary updated successfully" }
        let digest = try #require(life["sha256"] as? String)
        try #require(commits.count == 1 && commits[0]["sha256"] as? String == digest)
    }

    private func recordExit(_ child: Process, at reaped: Int64) throws {
        let receipt = try #require(receipt)
        try #require(child.terminationReason == .exit && child.terminationStatus == 0)
        life["reaped"] = true
        life["exitStatus"] = Int(child.terminationStatus)
        life["reapedNs"] = reaped
        try JSONSerialization.data(withJSONObject: life, options: .sortedKeys).write(to: receipt, options: .atomic)
        nextOrdinal += 1
    }

    private func wait(_ child: Process, seconds: Int) async throws {
        let deadline = ContinuousClock.now + .seconds(seconds)
        while child.isRunning {
            try #require(ContinuousClock.now < deadline, "Owned Agent did not exit within its deadline")
            try await Task.sleep(for: .milliseconds(50))
        }
    }

    private func signal(_ name: String, _ child: Process, _ cli: WendyE2ESession) async throws {
        let ticks = try #require(life["startTicks"] as? UInt64)
        let bin = try #require(signalIdentity)
        _ = try await check(cli, [name, String(child.processIdentifier), String(ticks), bin.path])
    }

    func clean(_ cli: WendyE2ESession) async throws {
        if let child = process {
            if child.isRunning && life["startTicks"] != nil {
                try await signal("kill", child, cli)
            }
            try await wait(child, seconds: 5)
            child.waitUntilExit()
            process = nil
        }
        if let state {
            try await requireClosedEndpoints(cli)
            try files.removeItem(at: state)
        }
    }
}
