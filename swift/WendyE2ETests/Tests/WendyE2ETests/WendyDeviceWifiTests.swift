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
        try #require(WendyE2EEnvironment.cliOS == .linux && WendyE2EEnvironment.agentOS == .linux)
        try #require(WendyE2EEnvironment.cliAddress == nil && WendyE2EEnvironment.agentAddress == nil)
        try #require(WendyE2EEnvironment.deviceAddress == "127.0.0.1:50051")
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try #require(ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] == nil)
        let python = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_DASHBOARD_PYTHON"])
        try #require(python.hasPrefix("/"))
        let observer = HTTPAppFixture.supportDirectory.appendingPathComponent("interactive_wifi.py").path
        let command = "\(HTTPAppFixture.quote(python)) -I \(HTTPAppFixture.quote(observer))"
        let scenario = CLIAndAgentScenario(after: { cli, _ in
            try await cli.sh("\(command) cleanup")
        })
        try await scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(command)
        }
    }
}
