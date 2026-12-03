import Foundation
import Subprocess

#if canImport(System)
    import System
#else
    import SystemPackage
#endif

private final class OwnedRunnerLocation: NSObject {}

extension WendyE2ESession {
    /// Run one foreground command on a local POSIX session machine.
    public func run(
        executable: String,
        arguments: [String] = [],
        environment: [String: String]? = nil,
        timeoutSeconds: Int,
        requireUTF8: Bool = false,
        recording: WendyProcessRecording = .publicCommand
    ) async throws -> WendyE2EShellResult {
        #if os(macOS) || os(Linux)
            guard (1...86400).contains(timeoutSeconds) else {
                throw WendyOwnedProcessError.invalidArguments
            }
            try Task.checkCancellation()
            let runner = try Self.ownedRunnerURL()
            let call = try self.prepareOwnedCommand(
                executable: executable,
                arguments: arguments,
                environment: environment,
                recording: recording
            )
            let data = try JSONEncoder().encode(
                WendyOwnedCommand(arguments: call.argv, timeoutSeconds: timeoutSeconds)
            )
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
                "wendy-process-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? FileManager.default.removeItem(at: directory) }
            let cancel = directory.appendingPathComponent("cancel")
            let start = ContinuousClock.now
            // Cancelling swift-subprocess would tear down the supervisor before it can reap.
            // Instead it observes our marker; always join its independent task before returning.
            let execution = Task {
                try await Subprocess.run(
                    .path(FilePath(runner.path)),
                    arguments: Arguments([directory.path]),
                    input: .array(Array(data)),
                    output: BytesOutput.bytes(limit: .max),
                    error: BytesOutput.bytes(limit: .max)
                )
            }
            let output = try await withTaskCancellationHandler {
                try await execution.value
            } onCancel: {
                _ = FileManager.default.createFile(atPath: cancel.path, contents: nil)
            }
            guard output.terminationStatus.isSuccess,
                let receipt = try? JSONDecoder().decode(
                    WendyOwnedExit.self,
                    from: Data(contentsOf: directory.appendingPathComponent("exit"))
                )
            else { throw WendyOwnedProcessError.supervisionFailed }
            let stdout: String
            var stderr: String
            if requireUTF8 {
                guard let text = String(validating: output.standardOutput, as: UTF8.self) else {
                    throw WendyOwnedProcessError.invalidUTF8(
                        stream: "stdout",
                        code: receipt.code,
                        signal: receipt.signal,
                        timedOut: receipt.timedOut
                    )
                }
                guard let diagnostics = String(validating: output.standardError, as: UTF8.self)
                else {
                    throw WendyOwnedProcessError.invalidUTF8(
                        stream: "stderr",
                        code: receipt.code,
                        signal: receipt.signal,
                        timedOut: receipt.timedOut
                    )
                }
                stdout = text
                stderr = diagnostics
            } else {
                stdout = String(decoding: output.standardOutput, as: UTF8.self)
                stderr = String(decoding: output.standardError, as: UTF8.self)
            }
            if receipt.timedOut {
                if !stderr.isEmpty && !stderr.hasSuffix("\n") { stderr += "\n" }
                stderr += "E2E command timed out after \(timeoutSeconds) seconds\n"
            }
            let termination: TerminationStatus =
                receipt.signal == 0 ? .exited(receipt.code) : .signaled(receipt.signal)
            var result = WendyE2EShellResult(
                machine: machine,
                command: call.command,
                processID: String(receipt.pid),
                status: WendyE2EShellStatus(receipt.timedOut ? .exited(124) : termination),
                duration: start.duration(to: .now),
                stdout: stdout,
                stderr: stderr
            )
            result.timedOut = receipt.timedOut
            result.descendantCleanupRequired = receipt.descendantCleanupRequired
            self.recordOwned(
                result,
                prefix: call.prefix,
                recording: recording,
                environment: environment
            )
            try Task.checkCancellation()
            return result
        #else
            throw WendyOwnedProcessError.unsupportedMachine
        #endif
    }

    static func ownedRunnerURL() throws -> URL {
        // SwiftPM places products next to the test executable or its .xctest bundle.
        let executable = URL(fileURLWithPath: CommandLine.arguments[0]).standardizedFileURL
        let directories = [
            executable.deletingLastPathComponent(),
            Bundle(for: OwnedRunnerLocation.self).bundleURL.deletingLastPathComponent(),
        ]
        for directory in directories {
            let runner = directory.appendingPathComponent("wendy-e2e-process")
            if FileManager.default.isExecutableFile(atPath: runner.path) { return runner }
        }
        throw WendyOwnedProcessError.runnerUnavailable
    }
}
