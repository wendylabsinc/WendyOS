import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

extension HTTPAppFixture {
    enum TCPExpectation: String { case unused, ready, refused }

    func checkTCP(_ cli: WendyE2ESession, _ expectation: TCPExpectation) async throws {
        try await Self.checkTCP(cli, expectation, host: httpHost, port: port)
    }

    static func checkTCP(
        _ cli: WendyE2ESession,
        _ expectation: TCPExpectation,
        host: String,
        port: Int
    ) async throws {
        #if os(macOS) || os(Linux)
            let tool: String
            if FirstAppWorkspace.local(cli) {
                tool =
                    URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent()
                    .appendingPathComponent("swift-e2e-testing")
                    .path
            } else if let bin = WendyE2EEnvironment.cliBinDirectory,
                bin.hasPrefix("/"), !bin.contains("$"), !bin.utf8.contains(0)
            {
                tool = URL(fileURLWithPath: bin).appendingPathComponent("swift-e2e-testing").path
            } else {
                throw AppsFixtureFiles.Failure.unsupportedSession
            }
            let result = try await cli.run(
                executable: tool,
                arguments: [
                    "http-app-tcp-probe", expectation.rawValue, host, String(port),
                ],
                timeoutSeconds: 30,
                requireUTF8: true
            )
            guard result.status.isSuccess else {
                throw AppTerminalError("HTTP app TCP probe \(result.status): \(result.stderr)")
            }
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }
}
