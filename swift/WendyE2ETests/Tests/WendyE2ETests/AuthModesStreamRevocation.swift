import Foundation
import Testing
import WendyE2ETesting

#if canImport(Darwin)
    import Darwin
#endif

/// Public A09 assertions shared by device-log and app-filtered callers. The
/// caller owns target readiness and the normal supervisor/restart lifecycle.
enum AuthModesStreamRevocation {
    enum Evidence: Sendable {
        case operatorAdded
        case app(String)

        var arguments: [String] {
            switch self {
            case .operatorAdded: ["--tail", "100"]
            case .app(let name): ["--app", name, "--tail", "20"]
            }
        }

        var endBoundSeconds: Int {
            switch self {
            case .operatorAdded: 5
            case .app: 15
            }
        }
        var ownerBoundSeconds: Int {
            switch self {
            case .operatorAdded: 5
            case .app: 30
            }
        }
        func reconnectBoundSeconds(commandTimeout: Int) -> Int {
            switch self {
            case .operatorAdded: 1
            case .app: commandTimeout
            }
        }

        var jsonRemoval: Bool {
            switch self {
            case .operatorAdded: true
            case .app: false
            }
        }

        func matches(_ text: String, fingerprint: String) -> Bool {
            switch self {
            case .operatorAdded:
                text.split(whereSeparator: \.isNewline).contains {
                    $0.contains(fingerprint) && $0.contains("key added as operator")
                }
            case .app(let name): text.contains(name)
            }
        }
    }

    struct StreamEnd: Encodable, Sendable {
        let pid: Int32
        let exitCode, signal: Int32
        let timedOut: Bool
        let elapsedAfterRemovalSeconds: Double
        let evidenceObserved, liveImmediatelyBeforeRemoval: Bool
        let historyReplayToLiveObserved: Bool?
        let streamEndBoundSeconds, reconnectBoundSeconds, ownerReadinessBoundSeconds: Int
        let diagnosticFlags: [String: Bool]
    }

    static func run(
        owner: AuthModesComputer,
        operatorKey: AuthModesComputer,
        evidence: Evidence,
        artifacts: URL,
        commandTimeoutSeconds: Int = 20,
        historyViewer: AuthModesComputer? = nil,
        verifyTarget: @Sendable () async throws -> Void = {},
        afterRemoval: @Sendable () async throws -> Void
    ) async throws {
        let cli = owner.cli
        try #require(cli.machine.isLocal && owner.address == operatorKey.address)
        let identity = try Data(contentsOf: URL(fileURLWithPath: operatorKey.identity.path))
        let initialKeys = try await owner.keys()
        try #require(
            initialKeys.contains {
                $0.fingerprint == operatorKey.identity.fingerprint && $0.role == "operator"
            }
        )
        let binary =
            (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin") + "/wendy"
        let (ended, before) = try await cli.withProcess(
            executable: binary,
            arguments: ["--json=false", "--device", owner.address, "device", "logs"]
                + evidence.arguments,
            environment: AuthModesDirectCLI.privateEnvironment(
                cli,
                configDirectory: operatorKey.directory
            ),
            mode: .pipes,
            timeoutSeconds: 40,
            recording: .privateCommand
        ) { stream in
            let pid = await stream.pid
            let evidenceDeadline = ContinuousClock.now.advanced(by: .seconds(10))
            var bytes: [UInt8] = []
            var observed = false
            while let next = try await stream.readStdout(deadline: evidenceDeadline) {
                bytes += next
                try AuthModesDirectCLI.requirePublic(Data(bytes), Data())
                observed = evidence.matches(
                    String(decoding: bytes, as: UTF8.self),
                    fingerprint: operatorKey.identity.fingerprint
                )
                if observed { break }
            }
            try #require(
                observed,
                "The selected stream must deliver its owned evidence before removal"
            )
            var historyReplayToLiveObserved: Bool?
            if case .operatorAdded = evidence {
                let viewer = try #require(historyViewer)
                let added = try await owner.success([
                    "device", "keys", "add", viewer.publicExport.path,
                    "--role", "viewer", "--label", "stream history viewer",
                ])
                let trusted = try JSONDecoder().decode(
                    AuthModesComputer.Key.self,
                    from: added.stdoutBytes
                )
                try #require(trusted.fingerprint == viewer.identity.fingerprint)
                try #require(trusted.role == "viewer")
                // The CLI prints this separator only after an IsHistory frame
                // and then a live log frame. A fresh ordinary key-add supplies
                // that live event; no protocol client or handler substitute.
                let historyDeadline = ContinuousClock.now.advanced(by: .seconds(5))
                while let next = try await stream.readStdout(deadline: historyDeadline) {
                    bytes += next
                    try AuthModesDirectCLI.requirePublic(Data(bytes), Data())
                    let text = String(decoding: bytes, as: UTF8.self)
                    if let separator = text.range(of: "── live ──────────────────────") {
                        let history = String(text[..<separator.lowerBound])
                        let live = String(text[separator.upperBound...])
                        let historyMatches = evidence.matches(
                            history,
                            fingerprint: operatorKey.identity.fingerprint
                        )
                        let freshLiveEvent = live.split(whereSeparator: \.isNewline).contains {
                            line in
                            if line.contains(viewer.identity.fingerprint) {
                                return line.contains("key added as viewer")
                            }
                            return false
                        }
                        if historyMatches, freshLiveEvent {
                            historyReplayToLiveObserved = true
                            break
                        }
                    }
                }
                try #require(
                    historyReplayToLiveObserved == true,
                    "Real history must precede the fresh live event"
                )
            }
            let before = try await owner.keys()
            // The owned child may still be between fork and exec at launch.
            // Its first real CLI output must precede the identity snapshot.
            let birth = try processBirth(pid, executable: binary)
            try await verifyTarget()
            try #require(
                try processBirth(pid, executable: binary) == birth,
                "The same actual stream child must still be live immediately before removal"
            )
            // Preserve the original caller's actual JSON or human receipt.
            let removed = try await owner.run(
                ["device", "keys", "remove", operatorKey.identity.fingerprint, "--yes"],
                json: evidence.jsonRemoval,
                timeoutSeconds: commandTimeoutSeconds
            )
            try removed.result.requireSuccess()
            let removedExpectedKey: Bool
            if evidence.jsonRemoval {
                struct Removal: Decodable { let removed: String }
                _ = try AuthModesJSON.object(removed.stdout)
                let acknowledgement = try JSONDecoder().decode(
                    Removal.self,
                    from: removed.stdoutBytes
                )
                removedExpectedKey =
                    removed.stderr.isEmpty
                    && acknowledgement.removed == operatorKey.identity.fingerprint
            } else {
                removedExpectedKey =
                    removed.stderr.isEmpty && removed.stdout.contains("Removed")
                    && removed.stdout.contains(operatorKey.identity.fingerprint)
            }
            try #require(removedExpectedKey, "Owner removal must identify the intended key")
            let acknowledged = ContinuousClock.now
            async let recovered: Void = afterRemoval()
            let exit = try await stream.wait(
                deadline: acknowledged.advanced(by: .seconds(evidence.endBoundSeconds))
            )
            let elapsed = acknowledged.duration(to: .now)
            try await recovered
            let stdout = Data(try await stream.stdoutSnapshot())
            let stderr = Data(try await stream.stderrSnapshot())
            try AuthModesDirectCLI.requirePublic(stdout, stderr)
            try #require(
                !exit.timedOut && exit.signal == 0 && elapsed <= .seconds(evidence.endBoundSeconds),
                "Revoked stream must end within its short bound without watchdog or test signal"
            )
            let combined = String(decoding: stdout + stderr, as: UTF8.self).lowercased()
            let noDeadlineError: Bool
            if combined.range(of: "context deadline exceeded") != nil {
                noDeadlineError = false
            } else {
                noDeadlineError = combined.range(of: "deadlineexceeded") == nil
            }
            #expect(noDeadlineError)
            let diagnostic = String(decoding: stderr, as: UTF8.self).lowercased()
            let noPanic = diagnostic.range(of: "panic:") == nil
            let noFatalError = diagnostic.range(of: "fatal error:") == nil
            try #require(noPanic, "A CLI panic is not transport revocation")
            try #require(noFatalError, "A fatal CLI error is not transport revocation")
            if exit.code != 0 {
                let recognizedTransportEnd = [
                    "unavailable", "eof", "does not trust", "connection closed",
                    "transport is closing",
                ].contains { diagnostic.range(of: $0) != nil }
                try #require(
                    recognizedTransportEnd,
                    "A nonzero stream exit must identify its transport end"
                )
            }
            // A clean EOF maps to CLI exit0; it is still a non-deadline end of
            // the former stream, rather than a requirement for an error exit.
            let parts = elapsed.components
            return (
                StreamEnd(
                    pid: pid,
                    exitCode: exit.code,
                    signal: exit.signal,
                    timedOut: exit.timedOut,
                    elapsedAfterRemovalSeconds: Double(parts.seconds) + Double(parts.attoseconds)
                        / 1e18,
                    evidenceObserved: observed,
                    liveImmediatelyBeforeRemoval: true,
                    historyReplayToLiveObserved: historyReplayToLiveObserved,
                    streamEndBoundSeconds: evidence.endBoundSeconds,
                    reconnectBoundSeconds: evidence.reconnectBoundSeconds(
                        commandTimeout: commandTimeoutSeconds
                    ),
                    ownerReadinessBoundSeconds: evidence.ownerBoundSeconds,
                    diagnosticFlags: [
                        "EOF": diagnostic.contains("eof"),
                        "unavailable": diagnostic.contains("unavailable"),
                        "trustRefusal": diagnostic.contains("does not trust"),
                        "connectionClosed": diagnostic.contains("connection closed")
                            || diagnostic.contains("transport is closing"),
                        "deadlineError": !noDeadlineError,
                    ]
                ), before
            )
        }
        try JSONEncoder().encode(ended).write(
            to: artifacts.appendingPathComponent("auth-modes-stream-end.json"),
            options: .atomic
        )
        print(
            "Auth operator stream ended: exit=\(ended.exitCode), signal=\(ended.signal), timedOut=\(ended.timedOut), secondsAfterRemoval=\(ended.elapsedAfterRemovalSeconds)"
        )
        try await waitForOwner(
            owner,
            commandTimeoutSeconds: commandTimeoutSeconds,
            readinessSeconds: evidence.ownerBoundSeconds
        )
        try await owner.access(shape: "closed", role: "owner", display: true)
        let refused = try await operatorKey.run(
            ["device", "access"],
            timeoutSeconds: evidence.reconnectBoundSeconds(commandTimeout: commandTimeoutSeconds)
        )
        let reconnectExit = try #require(refused.result.status.exitCode)
        try #require(reconnectExit != 0)
        let diagnostic = WendyE2EShellResult.readableErrorText(refused.stderr)
        let expectedRefusal =
            refused.result.status.isFailure
            && diagnostic.contains("does not trust this computer's key")
            && diagnostic.contains(operatorKey.identity.fingerprint)
        try #require(
            expectedRefusal,
            "Independent reconnect must refuse and identify the removed computer's key"
        )
        let remaining = try await owner.keys()
        let expected = before.filter { $0.fingerprint != operatorKey.identity.fingerprint }
        #expect(
            remaining.sorted { $0.fingerprint < $1.fingerprint }
                == expected.sorted { $0.fingerprint < $1.fingerprint }
        )
        try AuthModesDirectCLI.requireUnchanged(identity, at: operatorKey.identity.path)
    }

    /// Only the final structured CLI error can identify a failed subscription.
    /// Retry chatter and application stdout never participate in this decision.
    static func isExpectedKeylessEnd(_ stderr: String) -> Bool {
        guard let last = stderr.split(whereSeparator: \.isNewline).last,
            let error = try? AuthModesReadiness.diagnostic(in: String(last)),
            let message = error.message, !message.isEmpty, error.retryable != nil
        else { return false }
        return [
            "device_unreachable", "grpc_unavailable", "connection_closed",
            "unexpected_eof", "device_auth_required", "grpc_permission_denied",
        ]
        .contains(error.code ?? "")
            && !message.lowercased().contains("deadline")
    }

    #if os(Linux)
        /// A19 changes only the owner's keyless setting. Trust removal belongs to
        /// run() above; the caller checks the surviving app, roles and fresh refusal.
        static func keylessOff(
            owner: AuthModesComputer,
            caller: AuthModesComputer,
            app: String,
            evidence: String,
            agent: AuthModesOwnedAgent
        ) async throws -> (WendyE2EProcessExit, Double, String?) {
            let binary =
                (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin")
                + "/wendy"
            return try await owner.cli.withProcess(
                executable: binary,
                arguments: [
                    "--json", "--device", owner.address, "device", "logs", "--read-only", "--app",
                    app, "--tail",
                    "20",
                ],
                environment: AuthModesDirectCLI.privateEnvironment(
                    owner.cli,
                    configDirectory: caller.directory
                ),
                mode: .pipes,
                timeoutSeconds: 40,
                recording: .privateCommand
            ) { process in
                let pid = await process.pid
                let entryDeadline = ContinuousClock.now.advanced(by: .seconds(10))
                var bytes = Data()
                var observed = false
                struct Log: Decodable {
                    let service: String?
                    let body: String?
                }
                while let next = try await process.readStdout(deadline: entryDeadline) {
                    bytes.append(contentsOf: next)
                    try AuthModesDirectCLI.requirePublic(bytes, Data())
                    // Parse only complete JSONL records; retain an unfinished suffix
                    // for the next read rather than accepting malformed full lines.
                    for line in String(decoding: bytes, as: UTF8.self).split(
                        separator: "\n",
                        omittingEmptySubsequences: false
                    ).dropLast() {
                        _ = try AuthModesJSON.object(String(line))
                        let log = try JSONDecoder().decode(Log.self, from: Data(line.utf8))
                        try #require(log.service == app)
                        if log.body?.trimmingCharacters(in: .newlines) == evidence {
                            observed = true
                        }
                    }
                    if observed { break }
                }
                try #require(observed, "Keyless stream must deliver this actual owned app instance")
                let entryErrorBytes = Data(try await process.stderrSnapshot())
                try AuthModesDirectCLI.requirePublic(Data(), entryErrorBytes)
                let expectedEntry = AuthModesComputer.acceptsDiagnostic(
                    String(decoding: entryErrorBytes, as: UTF8.self),
                    connectionNotice: true,
                    address: owner.address
                )
                try #require(expectedEntry, "Unrelated stream setup diagnostics must fail")
                let birth = try processBirth(pid, executable: binary)
                try await agent.requireRunning()
                try #require(try processBirth(pid, executable: binary) == birth)
                let changed = try await owner.success(["device", "access", "keyless", "off"])
                struct Keyless: Decodable { let keylessApps: Bool }
                try #require(
                    try JSONDecoder().decode(Keyless.self, from: changed.stdoutBytes).keylessApps
                        == false
                )
                let acknowledged = ContinuousClock.now
                async let restarted: Void = agent.restartAfterMutation()
                let exit = try await process.wait(deadline: acknowledged.advanced(by: .seconds(15)))
                let elapsed = acknowledged.duration(to: .now)
                try await restarted
                let out = Data(try await process.stdoutSnapshot())
                let err = Data(try await process.stderrSnapshot())
                try AuthModesDirectCLI.requirePublic(out, err)
                try #require(
                    !exit.timedOut && exit.signal == 0 && elapsed <= .seconds(15),
                    "The stream must end without a watchdog, deadline or test signal"
                )
                var terminalCode: String?
                if exit.code != 0 {
                    let expectedEnd = isExpectedKeylessEnd(String(decoding: err, as: UTF8.self))
                    try #require(
                        expectedEnd,
                        "Nonzero exit requires its terminal transport/auth error"
                    )
                    let last = try #require(
                        String(decoding: err, as: UTF8.self).split(whereSeparator: \.isNewline).last
                    )
                    terminalCode = try AuthModesReadiness.diagnostic(in: String(last)).code
                }
                let parts = elapsed.components
                return (
                    exit, Double(parts.seconds) + Double(parts.attoseconds) / 1e18, terminalCode
                )
            }
        }
    #endif

    /// The physical caller's existing supervisor can settle after the stream
    /// ends. Retry only classified read transport failures or the known outgoing
    /// listener's missing role, never an authorization denial or a mutation.
    private static func waitForOwner(
        _ owner: AuthModesComputer,
        commandTimeoutSeconds: Int,
        readinessSeconds: Int
    ) async throws {
        let deadline = ContinuousClock.now.advanced(by: .seconds(readinessSeconds))
        while ContinuousClock.now < deadline {
            let result = try await owner.run(
                ["device", "access"],
                timeoutSeconds: commandTimeoutSeconds
            )
            guard ContinuousClock.now < deadline else { throw AuthModesReadiness.Failure.deadline }
            if result.result.status.isSuccess {
                try #require(result.stderr.isEmpty)
                _ = try AuthModesJSON.object(result.stdout)
                let access = try JSONDecoder().decode(
                    AuthModesComputer.Access.self,
                    from: result.stdoutBytes
                )
                try #require(access.shape == "closed" && !access.keylessApps)
                if access.yourRole == "owner" { return }
                try #require(access.yourRole.isEmpty, "An unexpected role is not restart readiness")
            } else {
                let diagnostic = try AuthModesReadiness.diagnostic(in: result.stderr)
                guard AuthModesReadiness.isTransientTransport(diagnostic) else {
                    throw AuthModesReadiness.Failure.unexpectedRefusal
                }
            }
            try await Task.sleep(for: .seconds(1))
        }
        throw AuthModesReadiness.Failure.deadline
    }

    /// Passive process identity observation; never signals or reaps the child.
    private static func processBirth(_ pid: Int32, executable: String) throws -> String {
        let expected = URL(fileURLWithPath: executable).resolvingSymlinksInPath().path
        #if os(Linux)
            let actual = try FileManager.default.destinationOfSymbolicLink(
                atPath: "/proc/\(pid)/exe"
            )
            try #require(actual == expected)
            let stat = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
            let end = try #require(stat.lastIndex(of: ")"))
            let fields = stat[stat.index(after: end)...].split(whereSeparator: \.isWhitespace)
            try #require(fields.count > 19 && !["Z", "X", "x"].contains(String(fields[0])))
            return String(fields[19])
        #elseif canImport(Darwin)
            var info = proc_bsdinfo()
            let size = MemoryLayout<proc_bsdinfo>.size
            try #require(
                proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, Int32(size)) == Int32(size)
                    && info.pbi_status != UInt32(SZOMB)
            )
            var path = [CChar](repeating: 0, count: 4 * Int(MAXPATHLEN))
            let count = proc_pidpath(pid, &path, UInt32(path.count))
            try #require(count > 0)
            let actual = String(
                decoding: path.prefix(Int(count)).prefix { $0 != 0 }.map { UInt8(bitPattern: $0) },
                as: UTF8.self
            )
            try #require(actual == expected)
            return "\(info.pbi_start_tvsec).\(info.pbi_start_tvusec)"
        #else
            throw AuthModesDirectCLI.ObservationError.changedIdentity
        #endif
    }
}
