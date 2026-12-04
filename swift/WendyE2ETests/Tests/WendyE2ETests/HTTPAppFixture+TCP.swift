import Foundation
import WendyE2ETesting

extension HTTPAppFixture {
    enum TCPExpectation: String { case unused, ready }

    func checkTCP(_ cli: WendyE2ESession, _ expectation: TCPExpectation) async throws {
        try await Self.checkTCP(cli, expectation, host: httpHost, port: port)
    }

    static func checkTCP(
        _ cli: WendyE2ESession, _ expectation: TCPExpectation, host: String, port: Int
    ) async throws {
        #if os(macOS) || os(Linux)
            if cli.machine.isLocal && cli.machine.os == .current {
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
                return
            }
        #endif

        // Split-host and Windows sessions must observe the socket on the CLI machine.
        let condition: String
        let timeout: String
        switch expectation {
        case .unused:
            timeout = "2"
            condition = "!= 0, 'fixture port already in use'"
        case .ready:
            timeout = "0.2"
            condition = "== 0, 'CLI claimed readiness before declared TCP probe passed'"
        }
        let script =
            "import socket; s=socket.socket(); s.settimeout(\(timeout)); assert s.connect_ex((\(String(reflecting: host)), \(port))) \(condition)"
        try await cli.sh("python3 -c \(Self.quote(script))")
    }
}
