import Foundation
import Testing
import WendyE2ETesting

struct InteractiveChatTurn: Decodable {
    let partial, answer: String
    let exit: Int
    let termios_restored: Bool
}

extension `'wendy chat'` {
    /**
     Sending a prompt from the composer displays a growing answer from the local model.
     Once the terminal is ready again, /quit closes the session and restores its modes.
     */
    @Test(
        .enabled(
            if: LocalChatFixture.enabled
                && ProcessInfo.processInfo.environment["WENDY_E2E_LOCAL_CHAT_INTERACTIVE"] == "true"
        )
    )
    func `streams an interactive local answer and quits from the composer`() async throws {
        let fixture = LocalChatFixture(turn: .interactive)
        try await fixture.scenario.run(authenticated: false, isolation: .perTest) { cli, _ in
            let (terminal, wire) = try await fixture.interactiveTurn(cli)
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
