import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

extension HTTPAppFixture {
    enum TCPExpectation: String { case unused, ready }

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
            guard FirstAppWorkspace.local(cli) else {
                throw AppsFixtureFiles.Failure.unsupportedSession
            }
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let result = try await cli.run(
                executable: tool.path,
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
