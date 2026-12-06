import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

extension HTTPAppFixture {
    enum TCPExpectation: String { case unused, ready, refused, denied }

    func checkTCP(_ cli: WendyE2ESession, _ expectation: TCPExpectation) async throws {
        try await Self.checkTCP(cli, expectation, host: httpHost, port: port)
    }

    static func checkTCP(
        _ cli: WendyE2ESession,
        _ expectation: TCPExpectation,
        host: String,
        port: Int,
        sandboxProfile: String? = nil
    ) async throws {
        #if os(macOS) || os(Linux)
            let tool = try tcpProbePath(cli)
            let arguments = ["http-app-tcp-probe", expectation.rawValue, host, String(port)]
            let result: WendyE2EShellResult
            if let sandboxProfile {
                guard cli.machine.os == .macOS else {
                    throw AppsFixtureFiles.Failure.unsupportedSession
                }
                result = try await cli.run(
                    executable: "/usr/bin/sandbox-exec",
                    arguments: ["-p", sandboxProfile, tool] + arguments,
                    timeoutSeconds: 30,
                    requireUTF8: true
                )
            } else {
                result = try await cli.run(
                    executable: tool,
                    arguments: arguments,
                    timeoutSeconds: 30,
                    requireUTF8: true
                )
            }
            guard result.status.isSuccess else {
                throw AppTerminalError("HTTP app TCP probe \(result.status): \(result.stderr)")
            }
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    static func tcpProbePath(_ cli: WendyE2ESession) throws -> String {
        if FirstAppWorkspace.local(cli) {
            return
                URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent()
                .appendingPathComponent("swift-e2e-testing")
                .path
        }
        guard let bin = WendyE2EEnvironment.cliBinDirectory,
            bin.hasPrefix("/"), !bin.contains("$"), !bin.utf8.contains(0)
        else {
            throw AppsFixtureFiles.Failure.unsupportedSession
        }
        return URL(fileURLWithPath: bin).appendingPathComponent("swift-e2e-testing").path
    }
}
