#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    /// Headless chat with a local Ollama model.
    @Suite(.serialized)
    struct `'wendy chat'` {
        /**
         Streams a local model's answer as JSON text events. The final answer contains the
         streamed text, and the completed usage report identifies the provider, model and
         token counts observed on the model connection.
         */
        @Test(.enabled(if: LocalChatFixture.enabled))
        func `'--json' streams a complete local answer with matching usage`() async throws {
            let fixture = LocalChatFixture(turn: .short)
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
                let prompt =
                    "In two short sentences explain why ice floats. Reply in prose without tools."
                let generation = try await fixture.sendJSON(prompt: prompt)
                try await generation.readToEnd()
                let turn = try await fixture.observation(prompt: prompt, interrupted: false)
                let usage = try turn.usage()
                let terminal = try #require(turn.events.last)
                #expect(turn.chunks.count >= 2)
                #expect(turn.wire.chunks.count >= 2)
                #expect(turn.text.utf8.elementsEqual(turn.wire.chunks.joined().utf8))
                #expect(terminal.type == "done")
                #expect(terminal.text?.utf8.elementsEqual(turn.text.utf8) == true)
                #expect(usage.complete)
                let counts = try #require(turn.wire.usage)
                #expect(usage.input_tokens == counts.prompt_tokens && usage.input_tokens > 0)
                #expect(usage.output_tokens == counts.completion_tokens && usage.output_tokens > 0)
                #expect(turn.wire.finishes == ["stop"] && turn.wire.done)
                #expect(turn.exit.signal_after == nil)
            }
        }

        /**
         A developer asks for a value from a file in the selected workspace. The model
         requests the read and receives the actual file contents before answering.
         */
        @Test(.enabled(if: LocalChatFixture.workspaceReadEnabled))
        func `reads a fresh workspace value in a first conversation`() async throws {
            let fixture = try LocalChatFixture(readTrial: 0)
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
                let expected = try #require(await fixture.workspaceValue)
                let prompt =
                    "Use workspace_read on fixture.txt in this project. Reply with the value from that file."
                let generation = try await fixture.sendJSON(prompt: prompt, workspaceRead: true)
                try await generation.readToEnd()
                let read = try await fixture.workspaceObservation(
                    prompt: prompt,
                    expected: expected
                )
                #expect(read.path == "fixture.txt" && !read.callID.isEmpty)
                #expect(read.toolResult == "1: \(expected)\n")
                #expect(read.finalAnswer.contains(expected))
            }
        }

        /**
         A second conversation receives the same request against a separate workspace.
         The read returns that workspace's independently chosen value.
         */
        @Test(.enabled(if: LocalChatFixture.workspaceReadEnabled))
        func `reads a fresh workspace value in a second conversation`() async throws {
            let fixture = try LocalChatFixture(readTrial: 1)
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
                let expected = try #require(await fixture.workspaceValue)
                let prompt =
                    "Use workspace_read on fixture.txt in this project. Reply with the value from that file."
                let generation = try await fixture.sendJSON(prompt: prompt, workspaceRead: true)
                try await generation.readToEnd()
                let read = try await fixture.workspaceObservation(
                    prompt: prompt,
                    expected: expected
                )
                #expect(read.path == "fixture.txt" && !read.callID.isEmpty)
                #expect(read.toolResult == "1: \(expected)\n")
                #expect(read.finalAnswer.contains(expected))
            }
        }

        /**
         Interrupting a live local generation after text starts closes its connection.
         The CLI reports incomplete usage and a cancellation error instead of completing
         an ordinary answer.
         */
        @Test(.enabled(if: LocalChatFixture.enabled))
        func `'--json' interrupts a streaming local answer after its first text`() async throws {
            let fixture = LocalChatFixture(turn: .cancel)
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
                let prompt =
                    "Explain how ice forms in twenty numbered paragraphs. Reply directly without tools."
                let generation = try await fixture.sendJSON(prompt: prompt)
                let first = try await generation.readUntilFirstText()
                try #require(!first.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                try await generation.interrupt()
                try await generation.readToEnd()
                let turn = try await fixture.observation(prompt: prompt, interrupted: true)
                let usage = try turn.usage()
                let signal = try #require(turn.exit.signal_after)
                let firstText = turn.firstNonblankAt
                #expect(
                    signal >= firstText && turn.exit.elapsed >= signal
                        && turn.exit.elapsed - signal < 10
                )
                #expect(turn.wire.chunks.joined().utf8.starts(with: turn.text.utf8))
                #expect(turn.wire.closed && turn.wire.finishes.isEmpty && !turn.wire.done)
                #expect(turn.wire.usage == nil && !usage.complete)
                #expect(turn.events.last?.type == "error")
                #expect(turn.events.last?.text?.contains("context canceled") == true)
                #expect(!turn.events.contains { $0.type == "done" })
            }
        }

        /**
         Sending a prompt from the composer displays a growing answer from the local model.
         Once the terminal is ready again, /quit closes the session and restores its modes.
         */
        @Test(
            .enabled(
                if: LocalChatFixture.enabled
                    && ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_INTERACTIVE"]
                        == "true"
            )
        )
        func `streams an interactive local answer and quits from the composer`() async throws {
            let fixture = LocalChatFixture(turn: .interactive)
            try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
                let prompt =
                    "In two short sentences explain why ice floats. Reply in prose without tools."
                let composer = try await fixture.openComposer()
                try await composer.send(prompt)
                let partial = try await composer.readStreamingAnswer()
                let completed = try await composer.readCompleteAnswer()
                try await composer.quit()
                let terminal = try await composer.finish()
                let wire = try await fixture.wire(prompt: prompt)
                #expect(terminal.partial == partial && terminal.answer == completed)
                let answer = wire.chunks.joined().split(whereSeparator: { $0.isWhitespace }).joined(
                    separator: " "
                )
                #expect(wire.model == "qwen2.5:0.5b" && wire.chunks.count >= 2)
                #expect(!terminal.partial.isEmpty && answer.hasPrefix(terminal.partial))
                #expect(terminal.partial.count < answer.count)
                #expect(terminal.answer == answer)
                #expect(wire.finishes == ["stop"] && wire.done)
                let usage = try #require(wire.usage)
                #expect(usage.prompt_tokens > 0 && usage.completion_tokens > 0)
                #expect(terminal.exit == 0 && terminal.termios_restored)
            }
        }
    }

#endif
