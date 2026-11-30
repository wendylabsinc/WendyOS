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
            let turn = try await fixture.run(cli)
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
     Interrupting a live local generation after text starts closes its connection.
     The CLI reports incomplete usage and a cancellation error instead of completing
     an ordinary answer.
     */
    @Test(.enabled(if: LocalChatFixture.enabled))
    func `'--json' interrupts a streaming local answer after its first text`() async throws {
        let fixture = LocalChatFixture(turn: .cancel)
        try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
            let turn = try await fixture.run(cli)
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
}
