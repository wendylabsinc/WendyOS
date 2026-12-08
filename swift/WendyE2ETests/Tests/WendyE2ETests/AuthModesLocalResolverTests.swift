import Foundation
import Testing
import WendyE2ETesting

#if canImport(Darwin)
    import Darwin
#endif

private let authModesLocalResolverEnabled: Bool = {
    #if os(macOS)
        WendyE2EMachine.cli.isLocal
            && FileManager.default.isExecutableFile(atPath: "/usr/bin/dns-sd")
    #else
        false
    #endif
}()

@Suite(.enabled(if: authModesLocalResolverEnabled, "Requires the macOS LocalOnly resolver tool"))
struct AuthModesLocalResolverTests {
    /** Real tooling boundary only: an owned non-product LocalOnly service on
     loopback, not a Wendy Agent, LAN/device observation or physical A20 pass. */
    @Test(.timeLimit(.minutes(1)))
    func `exact TXT observer reads an owned LocalOnly service and reaps both tools`() async throws {
        #if os(macOS)
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let token = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
                let target = try AuthModesDiscovery.Target(
                    instance: "Auth Modes " + token,
                    host: "auth-modes-" + token + ".local",
                    shape: .closed,
                    serviceType: "_authmode-qa._udp"
                )
                try await cli.withProcess(
                    executable: "/usr/bin/dns-sd",
                    arguments: [
                        "-lo", "-P", target.instance, target.serviceType, "local.", "9",
                        target.host, "127.0.0.1", "access=closed", "tls=true",
                    ],
                    mode: .pipes,
                    timeoutSeconds: 15,
                    terminationGraceSeconds: 2,
                    recording: .privateCommand
                ) { publisher in
                    let deadline = ContinuousClock.now.advanced(by: .seconds(5))
                    var registration: [UInt8] = []
                    while !String(decoding: registration, as: UTF8.self).contains(
                        "registered and active"
                    ) {
                        guard let bytes = try await publisher.readStdout(deadline: deadline) else {
                            throw AuthModesTXTObserver.Failure.resolverFailed
                        }
                        registration += bytes
                        try AuthModesDirectCLI.requirePublic(Data(registration), Data())
                    }
                    let result = try await AuthModesTXTObserver.observe(
                        cli,
                        target: target,
                        interfaceIndex: UInt32.max
                    )
                    #expect(result.resolvedHost == target.host && result.access == .closed)
                    try await publisher.signal(SIGTERM, deadline: .now.advanced(by: .seconds(2)))
                    let exit = try await publisher.wait(deadline: .now.advanced(by: .seconds(2)))
                    let out = Data(try await publisher.stdoutSnapshot())
                    let err = Data(try await publisher.stderrSnapshot())
                    try AuthModesDirectCLI.requirePublic(out, err)
                    #expect(!exit.timedOut && exit.signal == SIGTERM && err.isEmpty)
                }
            }
        #endif
    }
}
