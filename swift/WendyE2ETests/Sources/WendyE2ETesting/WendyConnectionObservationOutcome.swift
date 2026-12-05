#if os(macOS) || os(Linux)
    package import Foundation
    import Subprocess

    public enum WendyConnectionObservationFailure: Error, Equatable {
        case invalidRequest, invalidReply, missingExecutable, setup, execution, unavailable
        case transport(code: Int32, signal: Int32, timedOut: Bool)
    }

    package struct WendyConnectionObservationRequest: Codable, Sendable {
        package let executable: String
        package let arguments: [String]
        package let savedDefault: Bool
        package init(executable: String, arguments: [String], savedDefault: Bool) {
            self.executable = executable
            self.arguments = arguments
            self.savedDefault = savedDefault
        }
    }

    // One result, not a workspace or persistent RPC protocol. Streams remain
    // private until the caller applies its normal command/output assertions.
    package struct WendyConnectionObservationOutcome: Codable, Sendable {
        package static let capability = "wendy-e2e-observe-connections-v1"
        package static let limit = 8 * 1024 * 1024
        package var version = 1
        package var failure: String?
        package var code, signal: Int32?
        package var timedOut: Bool?
        package var pid: String?
        package var elapsed: Double?
        package var stdout, stderr: String?
        package var descendantCleanupRequired: Bool?
        package var descendantCleanupRequiredAfterLeaderInterrupt: Bool?

        package init(_ result: WendyE2EShellResult? = nil, failure: String? = nil) {
            self.failure = failure
            guard let result else { return }
            code = Int32(result.status.exitCode ?? -1)
            signal = result.status.terminationSignal ?? 0
            timedOut = result.timedOut
            pid = result.processID
            let duration = result.duration.components
            elapsed = Double(duration.seconds) + Double(duration.attoseconds) / 1e18
            stdout = result.stdout
            stderr = result.stderr
            descendantCleanupRequired = result.descendantCleanupRequired
            descendantCleanupRequiredAfterLeaderInterrupt =
                result.descendantCleanupRequiredAfterLeaderInterrupt
        }

        package func result(machine: WendyE2EMachine) throws -> WendyE2EShellResult {
            guard version == 1 else { throw WendyConnectionObservationFailure.invalidReply }
            switch failure {
            case "missingExecutable": throw WendyConnectionObservationFailure.missingExecutable
            case "setup": throw WendyConnectionObservationFailure.setup
            case "execution": throw WendyConnectionObservationFailure.execution
            case "invalidRequest": throw WendyConnectionObservationFailure.invalidRequest
            case nil: break
            default: throw WendyConnectionObservationFailure.invalidReply
            }
            guard let code, let signal, let timedOut, let elapsed, elapsed.isFinite, elapsed >= 0,
                let stdout, let stderr, pid != nil
            else { throw WendyConnectionObservationFailure.invalidReply }
            var result = WendyE2EShellResult(
                machine: machine,
                command: "<private connection-observed target command>",
                processID: pid,
                status: WendyE2EShellStatus(signal == 0 ? .exited(code) : .signaled(signal)),
                duration: .seconds(elapsed),
                stdout: stdout,
                stderr: stderr
            )
            result.timedOut = timedOut
            result.descendantCleanupRequired = descendantCleanupRequired
            result.descendantCleanupRequiredAfterLeaderInterrupt =
                descendantCleanupRequiredAfterLeaderInterrupt
            return result
        }

        package static func executeOnHost(
            _ request: WendyConnectionObservationRequest
        ) async -> Self {
            let env = ProcessInfo.processInfo.environment
            guard !request.executable.isEmpty, !request.executable.hasPrefix("-"),
                ([request.executable] + request.arguments).allSatisfy({ !$0.utf8.contains(0) }),
                env["HOME"]?.hasPrefix("/") == true
            else { return Self(failure: "invalidRequest") }
            let selected = env.filter { ["HOME", "PATH", "TMPDIR", "GOCOVERDIR"].contains($0.key) }
            let exists = executableExists(request.executable, path: env["PATH"] ?? "")
            do {
                let session = try await WendyE2ESession.begin(
                    for: .current,
                    workingDirectory: FileManager.default.currentDirectoryPath,
                    env: selected
                )
                // Preserve local listener/config/finally behavior even when the
                // executable cannot be found: its failure receipts still belong
                // to this attempted command, not a previous invocation.
                let result = try await session.runObservingConnections(
                    executable: request.executable,
                    arguments: request.arguments,
                    savedDefault: request.savedDefault
                )
                return Self(result, failure: exists ? nil : "missingExecutable")
            } catch WendyE2EConnectionObservationError.invalidSnapshot {
                return Self(failure: "setup")
            } catch WendyE2EConnectionObservationError.authenticatedSavedDefault {
                return Self(failure: "setup")
            } catch WendyE2EConnectionObservationError.unsupportedSession {
                return Self(failure: "setup")
            } catch {
                return Self(failure: exists ? "execution" : "missingExecutable")
            }
        }

        private static func executableExists(_ executable: String, path: String) -> Bool {
            let candidates =
                executable.contains("/")
                ? [executable]
                : path.split(
                    separator: ":",
                    omittingEmptySubsequences: false
                ).map { ($0.isEmpty ? "." : String($0)) + "/" + executable }
            return candidates.contains {
                var directory: ObjCBool = false
                return FileManager.default.fileExists(atPath: $0, isDirectory: &directory)
                    && !directory.boolValue && FileManager.default.isExecutableFile(atPath: $0)
            }
        }
    }
#endif
