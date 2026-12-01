import Foundation
import Testing
import WendyE2ETesting

actor LocalChatFixture {
    enum Turn: String { case short, cancel, interactive, service, read }

    static var enabled: Bool {
        ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT"] == "true"
    }

    let turn: Turn
    private let id = UUID().uuidString.lowercased()
    private var ownedDirectory: URL?

    private let workspaceValue: String?

    init(turn: Turn) {
        self.turn = turn
        workspaceValue = nil
    }

    static var workspaceReadEnabled: Bool {
        enabled && ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_READ_VALUES"] != nil
    }

    init(readTrial: Int) throws {
        let input = try #require(
            ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_READ_VALUES"]
        )
        let values = input.components(separatedBy: ",")
        try #require(values.count == 2 && Set(values).count == 2)
        try #require(values.allSatisfy { UUID(uuidString: $0)?.uuidString.lowercased() == $0 })
        turn = .read
        workspaceValue = values[readTrial]
    }

    nonisolated var scenario: CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, _ in try await self.prepare(cli) },
            after: { cli, _ in
                do { try await self.finish(cli) } catch {
                    Issue.record("Local chat cleanup failed: \(error)")
                    throw error
                }
            }
        )
    }

    private func prepare(_ cli: WendyE2ESession) async throws {
        try #require(
            WendyE2EMachineOS.current == .linux && cli.machine.isLocal
                && WendyE2EMachine.agent.isLocal
        )
        try #require(!WendyE2EEnvironment.parallel)
        let recorder = try #require(cli.recorder)
        let path = URL(fileURLWithPath: recorder.testDirectoryPath).appendingPathComponent(
            "local-chat-" + id
        )
        try await cli.sh("mkdir -m 700 -- " + LocalCLIAssertions.quote(path.path))
        ownedDirectory = path
        try await phase("prepare", cli, path)
    }

    private func finish(_ cli: WendyE2ESession) async throws {
        if let ownedDirectory { try await phase("finish", cli, ownedDirectory) }
    }

    private func phase(_ action: String, _ cli: WendyE2ESession, _ directory: URL) async throws {
        let driver = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Support/LocalChat/case.sh")
        let payload = try #require(
            ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_PAYLOAD"]
        )
        let bin = try #require(WendyE2EEnvironment.cliBinDirectory)
        var args = [
            driver.path, action, directory.path, turn.rawValue, payload, bin + "/wendy",
            cli.env["GOCOVERDIR"] ?? "",
        ]
        if action == "prepare", let workspaceValue { args.append(workspaceValue) }
        let command = "/bin/bash " + args.map(LocalCLIAssertions.quote).joined(separator: " ")
        if action == "run" && turn == .interactive {
            let id = self.id
            try await cli.pty(command) { result in
                try result.requireSuccess()
                // Linux script(1) can return zero even when its command failed.
                try #require(result.stdout.contains("Completed interactive service " + id))
                let raw = try Data(contentsOf: directory.appendingPathComponent("terminal.bin"))
                try #require(
                    !raw.isEmpty && result.stdout.contains(String(decoding: raw, as: UTF8.self))
                )
            }
        } else {
            try await cli.sh(command)
        }
    }

    func verifyWorkspaceRead(_ cli: WendyE2ESession) async throws {
        let path = try #require(ownedDirectory)
        let expected = try #require(workspaceValue)
        try await phase("run", cli, path)
        struct Read: Decodable {
            let path, callID, toolResult, finalAnswer: String
        }
        let read = try JSONDecoder().decode(
            Read.self,
            from: Data(contentsOf: path.appendingPathComponent("wire.json"))
        )
        #expect(read.path == "fixture.txt" && !read.callID.isEmpty)
        #expect(read.toolResult == "1: \(expected)\n")
        #expect(read.finalAnswer.contains(expected))
    }

    func runAgentService(_ cli: WendyE2ESession) async throws -> URL {
        let path = try #require(ownedDirectory)
        try await phase("run", cli, path)
        return path
    }

    func interactiveTurn(
        _ cli: WendyE2ESession
    ) async throws -> (InteractiveChatTurn, LocalChatObservation.Wire) {
        let path = try #require(ownedDirectory)
        try await phase("run", cli, path)
        let decoder = JSONDecoder()
        return (
            try decoder.decode(
                InteractiveChatTurn.self,
                from: Data(contentsOf: path.appendingPathComponent("terminal.json"))
            ),
            try decoder.decode(
                LocalChatObservation.Wire.self,
                from: Data(contentsOf: path.appendingPathComponent("wire.json"))
            )
        )
    }

    func run(_ cli: WendyE2ESession) async throws -> LocalChatObservation {
        let path = try #require(ownedDirectory)
        try await phase("run", cli, path)
        return try LocalChatObservation(directory: path, kind: turn)
    }
}

struct LocalChatObservation {
    struct Event: Decodable {
        let type: String
        let text: String?
        let usage: Usage?
        let agent_id: String?
    }
    struct Usage: Decodable {
        let provider, model: String
        let complete: Bool
        let input_tokens, output_tokens: Int
    }
    struct Wire: Decodable {
        struct Counts: Decodable {
            let prompt_tokens, completion_tokens: Int
        }
        let model: String
        let chunks, finishes: [String]
        let closed, done: Bool
        let usage: Counts?
    }
    struct Exit: Decodable {
        let exit: Int
        let elapsed: Double
        let signal_after: Double?
    }

    let events: [Event]
    let wire: Wire
    let exit: Exit
    let firstNonblankAt: Double
    var chunks: [String] { events.filter { $0.type == "text" }.compactMap(\.text) }
    var text: String { chunks.joined() }

    init(directory: URL, kind: LocalChatFixture.Turn) throws {
        func read(_ filename: String) throws -> Data {
            try Data(contentsOf: directory.appendingPathComponent(filename))
        }
        let decoder = JSONDecoder()
        let stream = try read(kind.rawValue + ".stdout")
        try #require(stream.last == 10)
        events = try stream.split(separator: 10).map {
            try decoder.decode(Event.self, from: Data($0))
        }
        wire = try decoder.decode(Wire.self, from: read("wire.json"))
        exit = try decoder.decode(Exit.self, from: read(kind.rawValue + ".exit.json"))
        let timeline = String(decoding: try read(kind.rawValue + ".events"), as: UTF8.self)
            .split(separator: "\n").map { $0.split(separator: " ") }
        try #require(timeline.allSatisfy { $0.count >= 2 })
        let observed = timeline.filter { $0[1] != "SIGINT" }
        try #require(observed.map { String($0[1]) } == events.map(\.type))
        let first = events.firstIndex {
            $0.type == "text"
                && $0.text?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == false
        }
        let index = try #require(first)
        firstNonblankAt = try #require(Double(observed[index][0]))
        let signals = timeline.indices.filter { timeline[$0][1] == "SIGINT" }
        if kind == .cancel {
            try #require(signals == [index + 1])
            try #require(Double(timeline[index + 1][0]) == exit.signal_after)
        } else {
            try #require(signals.isEmpty)
        }
        try #require(exit.exit == 0 && exit.elapsed > 0)
        try #require(events.first?.type == "status" && events.first?.text == "Thinking…")
        let terminal = kind == .short ? "done" : "error"
        let types = events.map(\.type)
        try #require(
            types == ["status"] + Array(repeating: "text", count: chunks.count) + [
                "usage", terminal,
            ]
        )
        try #require(events.allSatisfy { $0.agent_id == nil })
    }

    func usage() throws -> Usage {
        let reported = try #require(events.first { $0.type == "usage" }?.usage)
        try #require(
            reported.provider == "ollama" && reported.model == "qwen2.5:0.5b"
                && wire.model == reported.model
        )
        return reported
    }
}

struct InteractiveChatTurn: Decodable {
    let partial, answer: String
    let exit: Int
    let termios_restored: Bool
}
