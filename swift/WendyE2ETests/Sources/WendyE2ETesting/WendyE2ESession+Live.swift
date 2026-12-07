#if os(macOS) || os(Linux)
    import Foundation

    extension WendyE2ESession {
        /// Location of the tested sibling helper for fixture-owned POSIX role entry.
        public nonisolated static func processRunnerPath() throws -> String {
            try ownedRunnerURL().path
        }

        /// Starts a local owned child in this session's working directory.
        /// Nil environment uses the session environment; a nonnil dictionary replaces
        /// it, including PATH/GOCOVERDIR. Use privateCommand before sensitive work.
        public func startProcess(
            executable: String,
            arguments: [String] = [],
            environment: [String: String]? = nil,
            mode: WendyE2EProcessMode = .pipes,
            capture: WendyE2EProcessCapture = .boundedTranscript,
            timeoutSeconds: Double = 30,
            terminationGraceSeconds: Double = 2,
            transcriptLimit: Int = 2 * 1024 * 1024,
            recording: WendyProcessRecording = .publicCommand
        ) async throws -> WendyE2ELiveProcess {
            let prepared: (argv: [String], command: String, prefix: [String])
            if case .pty(_, _, let term) = mode {
                prepared = try prepareOwnedCommand(
                    executable: "/usr/bin/env",
                    arguments: ["TERM=\(term)", executable] + arguments,
                    environment: environment,
                    recording: recording
                )
            } else {
                prepared = try prepareOwnedCommand(
                    executable: executable,
                    arguments: arguments,
                    environment: environment,
                    recording: recording
                )
            }
            let child = try WendyE2ELiveProcess(
                session: self,
                argv: prepared.argv,
                command: prepared.command,
                prefix: prepared.prefix,
                environment: environment,
                mode: mode,
                capture: capture,
                timeoutSeconds: timeoutSeconds,
                terminationGraceSeconds: terminationGraceSeconds,
                transcriptLimit: transcriptLimit,
                recording: recording,
                runnerURL: Self.ownedRunnerURL()
            )
            try await child.begin()
            return child
        }

        /// Scope a live child so success, thrown assertions and cancellation all reap.
        public func withProcess<Result: Sendable>(
            executable: String,
            arguments: [String] = [],
            environment: [String: String]? = nil,
            mode: WendyE2EProcessMode = .pipes,
            capture: WendyE2EProcessCapture = .boundedTranscript,
            timeoutSeconds: Double = 30,
            terminationGraceSeconds: Double = 2,
            transcriptLimit: Int = 2 * 1024 * 1024,
            recording: WendyProcessRecording = .publicCommand,
            body: @Sendable (WendyE2ELiveProcess) async throws -> Result
        ) async throws -> Result {
            let process = try await startProcess(
                executable: executable,
                arguments: arguments,
                environment: environment,
                mode: mode,
                capture: capture,
                timeoutSeconds: timeoutSeconds,
                terminationGraceSeconds: terminationGraceSeconds,
                transcriptLimit: transcriptLimit,
                recording: recording
            )
            let result: Result
            do {
                result = try await body(process)
            } catch {
                // Cleanup errors are distinct and must be visible with the primary error.
                do { try await process.cleanup() } catch let cleanupError {
                    throw WendyE2EProcessScopeFailure(primary: error, cleanup: cleanupError)
                }
                throw error
            }
            try await process.cleanup()
            return result
        }
    }

    public struct WendyE2EProcessScopeFailure: Error, CustomStringConvertible {
        public let primary: any Error
        public let cleanup: any Error
        public var description: String {
            "Live process body and cleanup both failed: \(primary); cleanup: \(cleanup)"
        }
    }
#endif

#if os(Windows)
    extension WendyE2ESession {
        /// The owned process runner is available only on local POSIX hosts.
        public nonisolated static func processRunnerPath() throws -> String {
            throw WendyOwnedProcessError.unsupportedMachine
        }
    }
#endif
