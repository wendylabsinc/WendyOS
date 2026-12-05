#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    /// An actual PTY and display observer; the spec chooses when to send and quit.
    actor LocalChatComposer {
        let process: WendyE2ELiveProcess
        let directory: URL
        let start = ContinuousClock.now
        var deadline = ContinuousClock.now.advanced(by: .seconds(180))
        var screen: WendyE2ETerminalScreen
        var raw = Data()
        var events = Data()
        var prompt: String?
        var partial: String?
        var answer: String?
        var quitting = false

        init(process: WendyE2ELiveProcess, directory: URL) throws {
            self.screen = try WendyE2ETerminalScreen(rows: 48, columns: 128)
            self.process = process
            self.directory = directory
        }

        func record(_ action: String) throws {
            events.append(
                try JSONSerialization.data(withJSONObject: [
                    LocalChatRuntime.seconds(start), raw.count, action,
                ])
            )
            events.append(10)
            try events.write(to: directory.appendingPathComponent("terminal.events"))
        }

        func read() async throws -> Bool {
            guard let bytes = try await process.readStdout(deadline: deadline) else { return false }
            raw.append(contentsOf: bytes)
            try raw.write(to: directory.appendingPathComponent("terminal.bin"))
            try LocalChatWire.require(raw.count <= 4 << 20, "Terminal output exceeds four MiB")
            for reply in try screen.feed(bytes) {
                try await process.write(reply, deadline: deadline)
            }
            return true
        }

        func frame(_ wanted: String, prompt: String) async throws -> String {
            while try await read() {
                guard screen.x == 0 && screen.y == 47,
                    let (label, text) = screen.localChatPhase(prompt: prompt),
                    label == wanted
                else { continue }
                try Data((screen.display.joined(separator: "\n") + "\n").utf8).write(
                    to: directory.appendingPathComponent(label + ".screen")
                )
                try record(label)
                return text
            }
            throw LocalChatWire.Failure(
                description: "Terminal exited before its actual \(wanted) frame"
            )
        }

        func send(_ prompt: String) async throws {
            try LocalChatWire.require(
                self.prompt == nil && !prompt.contains("\n") && !prompt.contains("\r"),
                "Unexpected composer prompt"
            )
            _ = try await frame("ready", prompt: prompt)
            let attributes = try await process.terminalAttributes()
            try LocalChatWire.require(!attributes.isCanonical, "Composer did not enter raw mode")
            self.prompt = prompt
            try await process.write(Array((prompt + "\r").utf8), deadline: deadline)
            try record("Enter")
        }

        func readStreamingAnswer() async throws -> String {
            guard let prompt, partial == nil else {
                throw LocalChatWire.Failure(description: "Send a prompt before observing streaming")
            }
            let text = try await frame("streaming", prompt: prompt)
            partial = text
            return text
        }

        func readCompleteAnswer() async throws -> String {
            guard let prompt, partial != nil, answer == nil else {
                throw LocalChatWire.Failure(
                    description: "Observe a growing answer before completion"
                )
            }
            let text = try await frame("complete", prompt: prompt)
            answer = text
            return text
        }

        func quit() async throws {
            try LocalChatWire.require(
                answer != nil && !quitting,
                "Quit requires the completed composer"
            )
            try await process.write(Array("/quit\r".utf8), deadline: deadline)
            try record("/quit Enter")
            quitting = true
            deadline = min(deadline, .now.advanced(by: .seconds(12)))
        }

        func finish() async throws -> InteractiveChatTurn {
            try LocalChatWire.require(quitting, "Quit must be requested explicitly")
            while try await read() {}
            let exit = try await process.wait(deadline: deadline)
            try record("exit")
            let restored =
                try await process.terminalAttributes() == process.initialTerminalAttributes
            try await process.cleanup()
            guard let partial, let answer else {
                throw LocalChatWire.Failure(description: "Missing terminal observations")
            }
            let result = InteractiveChatTurn(
                partial: partial,
                answer: answer,
                exit: Int(exit.code),
                termios_restored: restored
            )
            try JSONEncoder().encode(result).write(
                to: directory.appendingPathComponent("terminal.json")
            )
            try LocalChatWire.require(
                exit.isSuccess && restored,
                "Composer exit or terminal restoration failed"
            )
            return result
        }
    }

#endif
