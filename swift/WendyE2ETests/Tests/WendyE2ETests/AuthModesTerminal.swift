import Foundation
import Testing
import WendyE2ETesting

/// Auth-specific prompt interpretation over the shared controlling PTY. No raw
/// transcript is recorded; the scenario asserts only the required public fields.
enum AuthModesTerminal {
    enum Failure: Error { case missingPrompt, timeout }

    struct Result: Sendable {
        let exit: WendyE2EProcessExit
        let text: String
    }

    static func plain(_ bytes: [UInt8]) -> String {
        String(decoding: bytes, as: UTF8.self)
            .replacingOccurrences(
                of: #"\x1b\[[0-?]*[ -/]*[@-~]"#,
                with: "",
                options: .regularExpression
            )
            .replacingOccurrences(of: "\r", with: "")
    }

    static func selected(_ text: String, target: String) -> Bool {
        text.split(separator: "\n").contains { row in
            row.range(
                of: #"^[ \t]*>[ \t]*"# + NSRegularExpression.escapedPattern(for: target)
                    + #"(?=[ \t]|$)"#,
                options: .regularExpression
            ) != nil
        }
    }

    static func call(
        _ computer: AuthModesComputer,
        arguments: [String],
        prompt: String,
        answer: [UInt8],
        target: String? = nil,
        device: Bool = false,
        timeoutSeconds: Int = 30
    ) async throws -> Result {
        let binary =
            (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin") + "/wendy"
        var environment = AuthModesDirectCLI.privateEnvironment(
            computer.cli,
            configDirectory: computer.directory,
            socketPath: computer.socketPath
        )
        // The supported plain-colour mode renders an explicit > cursor. Keep
        // selection observable instead of discarding a coloured highlight.
        environment["NO_COLOR"] = "1"
        let command = ["--json=false"] + (device ? ["--device", computer.address] : []) + arguments
        return try await computer.cli.withProcess(
            executable: computer.commandPrefix.first ?? binary,
            arguments: computer.commandPrefix.isEmpty
                ? command : Array(computer.commandPrefix.dropFirst()) + [binary] + command,
            environment: environment,
            mode: .pty(rows: 45, columns: 140, term: "xterm-256color"),
            timeoutSeconds: Double(timeoutSeconds),
            terminationGraceSeconds: 3,
            recording: .privateCommand
        ) { process in
            let deadline = ContinuousClock.now.advanced(by: .seconds(timeoutSeconds))
            var transcript: [UInt8] = []
            var navigationOffset: Int?
            var answered = false
            while let bytes = try await process.readStdout(deadline: deadline) {
                transcript += bytes
                try AuthModesDirectCLI.requirePublic(Data(transcript), Data())
                if navigationOffset == nil && !answered
                    && plain(transcript).range(of: prompt, options: .regularExpression) != nil
                {
                    // Capture all already-readable output before sending input.
                    // A selected target must occur in a later rendered frame.
                    transcript += try await process.consumeReadyStdout()
                    try AuthModesDirectCLI.requirePublic(Data(transcript), Data())
                    navigationOffset = transcript.count
                    try await process.write(answer, deadline: deadline)
                    if target == nil { answered = true }
                } else if let navigationOffset, let target, !answered {
                    let fresh = plain(Array(transcript[navigationOffset...]))
                    if selected(fresh, target: target) {
                        // Enter is a separate write and is never sent when the
                        // intended desktop row has not been observed selected.
                        try await process.write([13], deadline: deadline)
                        answered = true
                    }
                }
            }
            let exit = try await process.wait(deadline: deadline)
            let stderr = Data(try await process.stderrSnapshot())
            try AuthModesDirectCLI.requirePublic(Data(transcript), stderr)
            guard !exit.timedOut else { throw Failure.timeout }
            guard answered else { throw Failure.missingPrompt }
            return Result(exit: exit, text: plain(transcript))
        }
    }
}
