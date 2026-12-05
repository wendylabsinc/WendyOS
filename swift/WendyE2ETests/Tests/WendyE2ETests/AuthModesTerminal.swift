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
        let selectedTargets: [String]
        let selectedRows: [String]
    }

    struct Selection: Sendable {
        let prompt: String
        let answer: [UInt8]
        let target: String
        var seekTarget = false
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

    private static func lastSelectedRow(_ text: String) -> String? {
        text.split(separator: "\n").last { row in
            row.range(of: #"^[ \t]*>[ \t]*\S"#, options: .regularExpression) != nil
        }.map(String.init)
    }

    static func call(
        _ computer: AuthModesComputer,
        arguments: [String],
        prompt: String,
        answer: [UInt8],
        target: String? = nil,
        device: Bool = false,
        timeoutSeconds: Int = 30,
        seekTarget: Bool = false,
        followingSelection: Selection? = nil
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
            var following = followingSelection
            var activePrompt = prompt
            var activeAnswer = answer
            var activeTarget = target
            var activeSeek = seekTarget
            var promptOffset = 0
            var selectedTargets: [String] = []
            var selectedRows: [String] = []
            var lastNavigatedRow: String?
            func advance() {
                if let next = following {
                    activePrompt = next.prompt
                    activeAnswer = next.answer
                    activeTarget = next.target
                    activeSeek = next.seekTarget
                    following = nil
                    navigationOffset = nil
                    promptOffset = transcript.count
                    lastNavigatedRow = nil
                } else {
                    answered = true
                }
            }
            while let bytes = try await process.readStdout(deadline: deadline) {
                transcript += bytes
                try AuthModesDirectCLI.requirePublic(Data(transcript), Data())
                if navigationOffset == nil && !answered
                    && plain(Array(transcript[promptOffset...])).range(
                        of: activePrompt,
                        options: .regularExpression
                    ) != nil
                {
                    // Capture all already-readable output before sending input.
                    // A selected target must occur in a later rendered frame.
                    transcript += try await process.consumeReadyStdout()
                    try AuthModesDirectCLI.requirePublic(Data(transcript), Data())
                    navigationOffset = transcript.count
                    if activeSeek {
                        print(
                            "Auth picker menu witnessed; following selection pending=\(following != nil)"
                        )
                        let targetVisible =
                            activeTarget.map {
                                plain(Array(transcript[promptOffset...])).contains($0)
                            } ?? false
                        print("Auth picker expected target visible=\(targetVisible)")
                    }
                    if activeSeek, let target = activeTarget,
                        let row = lastSelectedRow(plain(Array(transcript[promptOffset...]))),
                        selected(row, target: target)
                    {
                        selectedTargets.append(target)
                        selectedRows.append(row)
                        if activeSeek {
                            print("Auth picker required active row witnessed before Enter")
                        }
                        try await process.write([13], deadline: deadline)
                        advance()
                    } else {
                        if activeSeek {
                            lastNavigatedRow = lastSelectedRow(
                                plain(Array(transcript[promptOffset...]))
                            )
                        }
                        try await process.write(activeAnswer, deadline: deadline)
                        if activeTarget == nil { advance() }
                    }
                } else if let offset = navigationOffset, let target = activeTarget, !answered {
                    let fresh = plain(Array(transcript[offset...]))
                    let row = lastSelectedRow(fresh)
                    let targetObserved =
                        activeSeek
                        ? row.map { selected($0, target: target) } == true
                        : selected(fresh, target: target)
                    if targetObserved {
                        // Enter is a separate write and is never sent when the
                        // intended row has not been observed selected.
                        selectedTargets.append(target)
                        selectedRows.append(row ?? "")
                        if activeSeek {
                            print("Auth picker required active row witnessed before Enter")
                        }
                        try await process.write([13], deadline: deadline)
                        advance()
                    } else if activeSeek, let row, row != lastNavigatedRow {
                        transcript += try await process.consumeReadyStdout()
                        try AuthModesDirectCLI.requirePublic(Data(transcript), Data())
                        lastNavigatedRow = row
                        navigationOffset = transcript.count
                        try await process.write([27, 91, 66], deadline: deadline)
                    }
                }
            }
            let exit = try await process.wait(deadline: deadline)
            let stderr = Data(try await process.stderrSnapshot())
            try AuthModesDirectCLI.requirePublic(Data(transcript), stderr)
            guard !exit.timedOut else { throw Failure.timeout }
            guard answered else { throw Failure.missingPrompt }
            return Result(
                exit: exit,
                text: plain(transcript),
                selectedTargets: selectedTargets,
                selectedRows: selectedRows
            )
        }
    }
}
