import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device wifi'` {
    /**
     In a terminal, the WiFi management table filters the networks visible to
     the selected device. Selecting a new secured network prompts for a masked
     password. Selecting the open peer switches the live connection without a
     password. Both associations deliver fresh payloads over the selected
     interface. Quitting with q restores the terminal and exits normally.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_QUALIFIED_WIFI_TABLE"] == "1"))
    func `connects to secured and open networks from the management table`() async throws {
        try await table(saved: false, filePath: #filePath, function: #function, line: #line)
    }

    /**
     Canceling a rank edit leaves the saved profiles intact. Committing the
     order changes their durable priorities. Forgetting the inactive network
     preserves the open peer's connection and the unrelated saved profile.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_QUALIFIED_WIFI_TABLE"] == "1"))
    func `ranks and forgets saved networks from the management table`() async throws {
        try await table(saved: true, filePath: #filePath, function: #function, line: #line)
    }
    private func table(saved: Bool, filePath: String, function: String, line: Int) async throws {
        #if os(Linux) || os(macOS)
        let scenario = CLIAndAgentScenario(after: { cli, _ in
            try await PrivateWiFiFixture.checked(cli).clean()
        })
        try await scenario.run(authenticated: false, filePath: filePath, function: function, line: line) { cli, _ in
            let fixture = try await PrivateWiFiFixture.checked(cli)
            try await fixture.manageTable(saved: saved)
        }
        #else
        throw AppTerminalError("Local Linux Wi-Fi fixture required")
        #endif
    }
}
