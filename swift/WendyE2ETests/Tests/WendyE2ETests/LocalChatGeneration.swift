#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    #if os(Linux)
        import Glibc
    #elseif os(macOS)
        import Darwin
    #endif

    /// A live JSON conversation. Sending and interrupting are separate operator actions.
    actor LocalChatGeneration {
        let runtime: LocalChatRuntime
        let process: WendyE2ELiveProcess
        let client: LocalChatRuntime.Pin
        let directory: URL
        let label: String
        let workspaceRead: Bool
        let start: ContinuousClock.Instant
        var deadline: ContinuousClock.Instant
        var raw = Data()
        var pending = Data()
        var timeline = ""
        var firstText: String?
        var signalAfter: Double?
        var readStarted = false
        var finished = false

        init(
            runtime: LocalChatRuntime,
            process: WendyE2ELiveProcess,
            client: LocalChatRuntime.Pin,
            directory: URL,
            label: String,
            workspaceRead: Bool,
            start: ContinuousClock.Instant
        ) {
            self.runtime = runtime
            self.process = process
            self.client = client
            self.directory = directory
            self.label = label
            self.workspaceRead = workspaceRead
            self.start = start
            self.deadline = start.advanced(by: .seconds(180))
        }

        func persist() throws {
            try raw.write(to: directory.appendingPathComponent(label + ".stdout"))
            try Data(timeline.utf8).write(to: directory.appendingPathComponent(label + ".events"))
        }

        func nextEvent() async throws -> [String: Any]? {
            while pending.firstIndex(of: 10) == nil {
                guard let bytes = try await process.readStdout(deadline: deadline) else {
                    try LocalChatWire.require(pending.isEmpty, "Unterminated CLI JSON event")
                    return nil
                }
                raw.append(contentsOf: bytes)
                pending.append(contentsOf: bytes)
                try persist()
                try LocalChatWire.require(raw.count <= 4 << 20, "CLI JSON output exceeds four MiB")
            }
            let end = pending.firstIndex(of: 10)!
            let line = Data(pending[..<end])
            pending = Data(pending[pending.index(after: end)...])
            let event = try LocalChatWire.object(line)
            let type = try LocalChatWire.string(event["type"])
            timeline += "\(LocalChatRuntime.seconds(start)) \(type)\n"
            try persist()
            if ["approval", "tool_start", "tool_result"].contains(type) || event["agent_id"] != nil
            {
                guard
                    workspaceRead && event["agent_id"] == nil
                        && event["tool"] as? String == "workspace_read"
                else {
                    throw LocalChatWire.Failure(
                        description: "Unexpected autonomous tool/delegation event"
                    )
                }
                if type == "tool_start" {
                    guard let arguments = event["arguments"] as? [String: Any] else {
                        throw LocalChatWire.Failure(description: "Missing workspace read arguments")
                    }
                    guard !readStarted && arguments["path"] as? String == "fixture.txt" else {
                        throw LocalChatWire.Failure(
                            description: "Unexpected workspace read request"
                        )
                    }
                    readStarted = true
                } else {
                    try LocalChatWire.require(
                        type == "tool_result" && readStarted,
                        "Unexpected workspace read result"
                    )
                }
            }
            if firstText == nil, type == "text", let text = event["text"] as? String,
                !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            {
                firstText = text
            }
            return event
        }

        func readUntilFirstText() async throws -> String {
            try LocalChatWire.require(
                !finished && firstText == nil,
                "First text was already consumed"
            )
            while (try await nextEvent()) != nil {
                if let firstText { return firstText }
            }
            throw LocalChatWire.Failure(
                description: "CLI exited without nonblank text to interrupt"
            )
        }

        func interrupt() async throws {
            try LocalChatWire.require(
                !finished && firstText != nil && signalAfter == nil,
                "Interrupt requires the first live text event"
            )
            try await runtime.signal(client, SIGINT)
            let stamp = LocalChatRuntime.seconds(start)
            signalAfter = stamp
            deadline = min(deadline, .now.advanced(by: .seconds(10)))
            timeline += "\(stamp) SIGINT \(client.pid)\n"
            try persist()
        }

        func readToEnd() async throws {
            try LocalChatWire.require(!finished, "Conversation was already consumed")
            do {
                while (try await nextEvent()) != nil {}
                let exit = try await process.wait(deadline: deadline)
                let err = try await process.stderrSnapshot()
                try Data(err).write(to: directory.appendingPathComponent(label + ".stderr"))
                var receipt: [String: Any] = [
                    "exit": exit.code, "elapsed": LocalChatRuntime.seconds(start),
                    "signal_after": signalAfter.map { $0 as Any } ?? NSNull(),
                    "signal": exit.signal, "timedOut": exit.timedOut, "launcherPID": exit.pid,
                ]
                receipt["clientPID"] = client.pid
                try await runtime.save(label + ".exit.json", receipt)
                try await process.cleanup()
                try await runtime.save(
                    label + ".reap.json",
                    ["returncode": exit.code, "trailing_bytes": 0]
                )
                finished = true
                try LocalChatWire.require(exit.isSuccess, "Real CLI did not exit normally")
            } catch {
                // The scenario after hook owns cancellation/reaping; retain already observed bytes now.
                try persist()
                throw error
            }
        }
    }

#endif
