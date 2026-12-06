#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    actor LocalChatFixture {
        enum Turn: String { case short, cancel, interactive, service, read }

        static var enabled: Bool {
            ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT"] == "true"
        }

        static var workspaceReadEnabled: Bool {
            enabled
                && ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_READ_VALUES"] != nil
        }

        let turn: Turn
        let workspaceValue: String?
        private var runtime: LocalChatRuntime?

        init(turn: Turn) {
            self.turn = turn
            workspaceValue = nil
        }

        init(readTrial: Int) throws {
            let input = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_READ_VALUES"]
            )
            let values = input.components(separatedBy: ",")
            try #require(
                values.count == 2 && Set(values).count == 2 && values.indices.contains(readTrial)
            )
            try #require(values.allSatisfy { UUID(uuidString: $0)?.uuidString.lowercased() == $0 })
            turn = .read
            workspaceValue = values[readTrial]
        }

        nonisolated var scenario: CLIAndAgentScenario {
            CLIAndAgentScenario(
                before: { cli, _ in try await self.prepare(cli) },
                after: { _, _ in
                    do { try await self.finish() } catch {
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
            let payload = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_PAYLOAD"]
            )
            let bin = try #require(WendyE2EEnvironment.cliBinDirectory)
            let directory = URL(fileURLWithPath: recorder.testDirectoryPath).appendingPathComponent(
                "local-chat-" + UUID().uuidString.lowercased()
            )
            try #require(directory.path == directory.resolvingSymlinksInPath().path)
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700],
                ofItemAtPath: directory.path
            )
            let runtime = try LocalChatRuntime(cli: cli, directory: directory, kind: turn)
            self.runtime = runtime
            try await runtime.prepare(
                payload: URL(fileURLWithPath: payload),
                binary: URL(fileURLWithPath: bin).appendingPathComponent("wendy"),
                workspaceValue: workspaceValue
            )
            try await runtime.startProvider()
        }

        private func finish() async throws {
            if let runtime { try await runtime.finish() }
        }

        func sendJSON(
            prompt: String,
            workspaceRead: Bool = false
        ) async throws -> LocalChatGeneration {
            try await #require(runtime).startJSON(prompt: prompt, workspaceRead: workspaceRead)
        }

        func observation(prompt: String, interrupted: Bool) async throws -> LocalChatObservation {
            let runtime = try #require(runtime)
            _ = try await runtime.observeWire(prompt: prompt, interrupted: interrupted)
            return try LocalChatObservation(directory: runtime.directory, kind: turn)
        }

        func workspaceObservation(
            prompt: String,
            expected: String
        ) async throws -> LocalChatWire.WorkspaceRead {
            try await #require(runtime).observeWorkspaceRead(prompt: prompt, value: expected)
        }

        func openComposer() async throws -> LocalChatComposer {
            try await #require(runtime).openComposer()
        }

        func wire(prompt: String) async throws -> LocalChatObservation.Wire {
            let data = try await #require(runtime).observeWire(prompt: prompt, interrupted: false)
            return try JSONDecoder().decode(LocalChatObservation.Wire.self, from: data)
        }

        func agentService(name: String) async throws -> LocalChatAgentService {
            let runtime = try #require(runtime)
            let service = try LocalChatAgentService(
                runtime: runtime,
                directory: runtime.directory,
                name: name
            )
            try await service.prepare()
            return service
        }

        func observationDirectory() throws -> URL { try #require(runtime).directory }

        func modelLog() async throws -> String {
            let runtime = try #require(runtime)
            let server = try #require(await runtime.providerServer)
            return String(decoding: try await server.launcher.stdoutSnapshot(), as: UTF8.self)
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

    struct InteractiveChatTurn: Codable {
        let partial, answer: String
        let exit: Int
        let termios_restored: Bool
    }

#endif
