import ArgumentParser
import Foundation

#if os(macOS) || os(Linux)
    import Subprocess
    #if canImport(System)
        import System
    #else
        import SystemPackage
    #endif
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif
#endif

/// E2ETest.sh's suite deadline, separate from individual command deadlines.
struct SuiteWatchdogCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_suite",
        abstract: "Internal E2ETest.sh suite watchdog.",
        shouldDisplay: false
    )

    @Option var timeoutSeconds: Int
    @Option var timeoutPath: String
    @Argument(parsing: .captureForPassthrough) var command: [String]

    mutating func validate() throws {
        if command.first == "--" { command.removeFirst() }
        guard timeoutSeconds >= 0, !command.isEmpty else {
            throw ValidationError("A nonnegative suite timeout and a command are required.")
        }
    }

    mutating func run() async throws {
        #if os(macOS) || os(Linux)
            let status = try await SuiteWatchdog(
                timeoutSeconds: timeoutSeconds,
                timeoutURL: URL(fileURLWithPath: timeoutPath)
            ).run(command)
            if status != 0 { throw ExitCode(status) }
        #else
            throw ValidationError("The shell suite watchdog requires macOS or Linux.")
        #endif
    }
}

#if os(macOS) || os(Linux)
    struct SuiteWatchdog {
        let timeoutSeconds: Int
        let timeoutURL: URL

        private struct TimeoutReceipt: Encodable, Sendable {
            let kind = "wendy-e2e-timeout"
            let phase = "swift test"
            let timeoutSeconds: Int
            let elapsedSeconds: Double
            let terminatedAt: String
            let signal: String
            let exitStatus = 124
            let message: String
        }

        func run(_ command: [String]) async throws -> Int32 {
            let started = ContinuousClock.now
            let lease = timeoutSeconds > 0 ? try SuiteWatchdogLease(beside: timeoutURL) : nil
            defer { lease?.close() }
            var environment = ProcessInfo.processInfo.environment
            if let lease { environment["WENDY_E2E_PROCESS_LEASE"] = lease.path }
            var options = PlatformOptions()
            // Same boundary as Python's start_new_session=True. The run body
            // finishes before swift-subprocess reaps the leader, pinning PGID.
            options.createSession = true
            let result = try await Subprocess.run(
                .name(command[0]),
                arguments: Arguments(Array(command.dropFirst())),
                environment: .custom(
                    Dictionary(
                        uniqueKeysWithValues: environment.map {
                            (Environment.Key(rawValue: $0.key)!, $0.value)
                        }
                    )
                ),
                platformOptions: options,
                // The old Python entry read its program from stdin to EOF.
                input: .none,
                output: .fileDescriptor(.standardOutput, closeAfterSpawningProcess: false),
                error: .fileDescriptor(.standardError, closeAfterSpawningProcess: false)
            ) { process in
                let pid = process.processIdentifier.value
                let deadline: ContinuousClock.Instant? =
                    timeoutSeconds > 0 ? started.advanced(by: .seconds(timeoutSeconds)) : nil
                let naturalExit = try await Self.waitForExit(pid, until: deadline)
                let drained = try await lease?.revokeAndDrain() ?? true
                if naturalExit {
                    guard drained else {
                        throw SuiteWatchdogFailure("owned supervisor drain was not verified")
                    }
                    // Even a naturally exited suite may leave children retaining
                    // inherited output. Signal while its unreaped PID pins PGID.
                    try await Self.signalGroup(pid, SIGKILL)
                    return Optional<TimeoutReceipt>.none
                }

                if drained {
                    print("==> Owned command supervisors released their suite leases")
                } else {
                    print("==> ERROR: owned supervisor drain was not verified")
                }
                let elapsed = started.duration(to: .now)
                let message =
                    "Swift E2E test process exceeded \(timeoutSeconds) seconds and was "
                    + "terminated before the GitHub Actions job timeout."
                print("::error::\(message)")
                print("==> \(message)")
                try await Self.signalGroup(pid, SIGTERM)
                var signal = "SIGTERM"
                if try await !Self.waitForExit(pid, until: .now.advanced(by: .seconds(30))) {
                    print("==> Swift E2E test process did not exit after SIGTERM; sending SIGKILL")
                    try await Self.signalGroup(pid, SIGKILL)
                    signal = "SIGKILL"
                    guard try await Self.waitForExit(pid, until: .now.advanced(by: .seconds(30)))
                    else {
                        throw SuiteWatchdogFailure(
                            "Swift E2E test process did not exit after SIGKILL"
                        )
                    }
                }
                // A TERM handler exiting zero does not establish descendant
                // cleanup. The direct leader still pins the original group.
                try await Self.signalGroup(pid, SIGKILL)
                let parts = elapsed.components
                return TimeoutReceipt(
                    timeoutSeconds: timeoutSeconds,
                    elapsedSeconds: ((Double(parts.seconds) + Double(parts.attoseconds) / 1e18)
                        * 1000)
                        .rounded() / 1000,
                    terminatedAt: ISO8601DateFormatter().string(from: Date()),
                    signal: signal,
                    message: message
                )
            }
            // Only observe after reaping: never send a signal using a released
            // PID/PGID. A failed absence check is not a clean drain receipt.
            let groupGone = await Self.waitForGroupAbsence(result.processIdentifier.value)
            guard groupGone else {
                throw SuiteWatchdogFailure("suite process group drain was not verified")
            }
            if let receipt = result.closureOutput {
                let encoder = JSONEncoder()
                encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
                try FileManager.default.createDirectory(
                    at: timeoutURL.deletingLastPathComponent(),
                    withIntermediateDirectories: true
                )
                var bytes = try encoder.encode(receipt)
                bytes.append(0x0A)
                try bytes.write(to: timeoutURL, options: .atomic)
                return 124
            }
            switch result.terminationStatus {
            case .exited(let code): return code
            // Python sys.exit(Popen.returncode) preserves a negative signal as
            // its low exit byte, rather than the shell's conventional 128+signal.
            case .signaled(let signal): return -signal
            }
        }

        private static func waitForExit(
            _ pid: pid_t,
            until deadline: ContinuousClock.Instant?
        ) async throws -> Bool {
            while true {
                var info = siginfo_t()
                let status = waitid(P_PID, id_t(pid), &info, WEXITED | WNOHANG | WNOWAIT)
                guard status == 0 || errno == EINTR else {
                    throw SuiteWatchdogFailure("cannot observe suite leader (errno \(errno))")
                }
                #if os(macOS)
                    let observedPID = info.si_pid
                #else
                    let observedPID = info._sifields._sigchld.si_pid
                #endif
                if status == 0 && observedPID == pid { return true }
                if let deadline, .now >= deadline { return false }
                try await Task.sleep(for: .milliseconds(10))
            }
        }

        static func signalGroup(
            _ pid: pid_t,
            _ signal: Int32,
            send: (pid_t, Int32) -> Int32 = { kill($0, $1) }
        ) async throws {
            let status = send(-pid, signal)
            let signalError = errno
            if status == 0 || signalError == ESRCH { return }
            #if os(macOS)
                // Darwin can reject a dying group before its leader is waitable.
                // Keep the direct leader unreaped and bound that exit observation;
                // a live or unobservable leader is still an error. Reaping below
                // must then establish that the original group is absent.
                if signalError == EPERM,
                    try await waitForExit(pid, until: .now.advanced(by: .seconds(2)))
                {
                    return
                }
            #endif
            throw SuiteWatchdogFailure(
                "cannot signal suite group \(pid) with signal \(signal) (errno \(signalError))"
            )
        }

        private static func waitForGroupAbsence(_ pid: pid_t) async -> Bool {
            let deadline = ContinuousClock.now.advanced(by: .seconds(2))
            while true {
                if kill(-pid, 0) != 0 && errno == ESRCH { return true }
                if .now >= deadline { return false }
                // Finish cleanup even if the caller cancelled its task.
                try? await Task.sleep(for: .milliseconds(10))
            }
        }
    }

    private struct SuiteWatchdogFailure: Error, CustomStringConvertible {
        let description: String
        init(_ description: String) { self.description = "E2E suite watchdog: " + description }
    }

    private final class SuiteWatchdogLease {
        let path: String
        private let descriptor: Int32
        private var revoked = false

        init(beside receipt: URL) throws {
            let directory = receipt.deletingLastPathComponent()
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: true
            )
            var template = Array(
                directory.appendingPathComponent(".owned-process-XXXXXX").path.utf8CString
            )
            descriptor = mkstemp(&template)
            guard descriptor >= 0 else { throw SuiteWatchdogFailure("cannot create suite lease") }
            path = String(
                decoding: template.dropLast().map { UInt8(bitPattern: $0) },
                as: UTF8.self
            )
            guard fcntl(descriptor, F_SETFD, FD_CLOEXEC) == 0 else {
                close()
                throw SuiteWatchdogFailure("cannot protect suite lease descriptor")
            }
        }

        // The run body owns this lease until its final defer closes it. Inherit
        // that caller's isolation without requiring newer Swift language syntax.
        func revokeAndDrain(isolation: isolated (any Actor)? = #isolation) async throws -> Bool {
            if unlink(path) != 0 && errno != ENOENT {
                throw SuiteWatchdogFailure("cannot revoke suite lease (errno \(errno))")
            }
            revoked = true
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
            while true {
                if flock(descriptor, LOCK_EX | LOCK_NB) == 0 { return true }
                guard errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR else {
                    throw SuiteWatchdogFailure("cannot check suite lease drain (errno \(errno))")
                }
                if .now >= deadline { return false }
                try await Task.sleep(for: .milliseconds(10))
            }
        }

        func close() {
            if !revoked { _ = unlink(path) }
            #if os(macOS)
                _ = Darwin.close(descriptor)
            #else
                _ = Glibc.close(descriptor)
            #endif
        }
    }

#endif
