import Foundation
import WendyE2ETesting

/// Bounded, read-only readiness and classification. The caller owns the target's
/// process lifetime; an authorization result never becomes a transport retry.
enum AuthModesReadiness {
    struct Diagnostic: Decodable, Sendable {
        let code: String?
        let message: String?
        let retryable: Bool?
    }

    enum Failure: Error {
        case missingDiagnostic
        case invalidInventory
        case unexpectedRefusal
        case deadline
    }

    enum Decision: String, Sendable {
        case allowed
        case denied
        case transportRetry = "transport_retry"
    }

    static func diagnostic(in stderr: String) throws -> Diagnostic {
        for line in stderr.split(whereSeparator: \.isNewline).reversed() {
            guard let object = try? AuthModesJSON.object(String(line)),
                let envelope = object as? [String: Any],
                let error = envelope["error"] as? [String: Any]
            else { continue }
            return try JSONDecoder().decode(
                Diagnostic.self,
                from: JSONSerialization.data(withJSONObject: error)
            )
        }
        throw Failure.missingDiagnostic
    }

    static func isTransientTransport(_ error: Diagnostic) -> Bool {
        let message = (error.message ?? "").lowercased()
        if ["permission", "unauth", "does not trust", "certificate", "identity", "pin mismatch"]
            .contains(where: message.contains)
        {
            return false
        }
        if error.code == "device_unreachable" && error.retryable == true { return true }
        return ["grpc_unavailable", "connection_closed", "unexpected_eof"].contains(error.code)
            && [
                "eof", "connection reset", "connection refused", "connection closed",
                "transport is closing",
            ]
            .contains(where: message.contains)
    }

    static func isExpectedKeyRefusal(_ error: Diagnostic) -> Bool {
        error.code == "device_auth_required"
            && (error.message ?? "").contains("does not trust this computer's key")
    }

    static func classify(
        exit: Int,
        stdout: String,
        stderr: String,
        allowed: Bool
    ) throws -> Decision {
        if exit == 0 {
            guard try AuthModesJSON.object(stdout) is [Any] else {
                throw Failure.invalidInventory
            }
            return .allowed
        }
        let error = try diagnostic(in: stderr)
        if !allowed && isExpectedKeyRefusal(error) { return .denied }
        if isTransientTransport(error) { return .transportRetry }
        throw Failure.unexpectedRefusal
    }

    /// Repeats only the public read. Each command retains the original hard
    /// ten-second watchdog; the overall forty-second barrier is not mutation retry.
    static func wait(
        for computer: AuthModesComputer,
        allowed: Bool,
        verifyTarget: @Sendable () async throws -> Void
    ) async throws {
        try await observe(allowed: allowed, verifyTarget: verifyTarget) {
            try await computer.run(["device", "apps", "list"], timeoutSeconds: 10)
        }
    }

    /// Native entry for the live caller. env applies the same two
    /// overrides as the original Python child while preserving the session HOME,
    /// PATH and native-counter environment; no credential/config copy is made.
    static func wait(
        _ cli: WendyE2ESession,
        device: String,
        configuration: URL,
        allowed: Bool,
        verifyTarget: @Sendable () async throws -> Void
    ) async throws {
        let binary =
            (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin") + "/wendy"
        try await observe(allowed: allowed, verifyTarget: verifyTarget) {
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: [
                    "WENDY_CONFIG_DIR=" + configuration.path, "WENDY_RUN_NO_CLOUD_FALLBACK=1",
                    binary, "--json", "--device", device, "device", "apps", "list",
                ],
                timeoutSeconds: 10,
                recording: .privateCommand
            )
            let stdout = Data(result.stdout.utf8)
            let stderr = Data(result.stderr.utf8)
            try AuthModesDirectCLI.requirePublic(stdout, stderr)
            guard !result.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
            return AuthModesDirectCLI.Output(
                result: result,
                stdoutBytes: stdout,
                stderrBytes: stderr
            )
        }
    }

    private static func observe(
        allowed: Bool,
        verifyTarget: @Sendable () async throws -> Void,
        read: @Sendable () async throws -> AuthModesDirectCLI.Output
    ) async throws {
        let clock = ContinuousClock()
        let start = clock.now
        var barrier = Barrier(allowed: allowed)
        var attempts = 0
        while start.duration(to: clock.now) < .seconds(40) {
            try await verifyTarget()
            let result = try await read()
            guard let code = result.result.status.exitCode else { throw Failure.unexpectedRefusal }
            let decision = try classify(
                exit: code,
                stdout: result.stdout,
                stderr: result.stderr,
                allowed: allowed
            )
            try await verifyTarget()
            attempts += 1
            let elapsed = start.duration(to: clock.now)
            print(
                "Auth app read: decision=\(decision.rawValue), attempt=\(attempts), elapsed=\(elapsed)"
            )
            if barrier.observe(decision, elapsed: elapsed) { return }
            try await Task.sleep(for: .milliseconds(500))
        }
        throw Failure.deadline
    }

    /// Two expected observations after the restart's six-second grace period.
    /// This establishes read readiness, not a process identity or mutation retry.
    struct Barrier {
        let allowed: Bool
        private(set) var consecutive = 0

        mutating func observe(_ decision: Decision, elapsed: Duration) -> Bool {
            let expected = allowed ? decision == .allowed : decision == .denied
            consecutive = expected && elapsed >= .seconds(6) ? consecutive + 1 : 0
            return consecutive >= 2
        }
    }
}
