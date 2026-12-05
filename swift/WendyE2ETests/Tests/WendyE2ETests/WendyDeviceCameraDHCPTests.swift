import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device camera dhcp'` {
    private static let fixture = ProcessInfo.processInfo.environment["WENDY_E2E_CAMERA_DHCP_CASE"]

    private struct Lease: Equatable, Decodable {
        let mac: String
        let address: String
        let expiresAfterBootNanos: Int64
    }

    private struct Receipt: Decodable {
        let states: [String]
        let client: String
        let serverCIDR: String
        let reportedAddresses: [String]
        let lease: Lease
        let retained: Lease
        let competingServer: String?
    }

    private func exercise(_ mode: CameraDHCPLease.Mode, filePath: String = #filePath, function: String = #function, line: Int = #line) async throws -> Receipt {
        #if os(Linux)
        let hooks = CLIAndAgentScenario(before: { cli, agent in
            try #require(cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux)
            try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
            try await CameraDHCPLifecycle(cli).boundary(cleanup: false)
        }, after: { cli, _ in
            try await CameraDHCPLifecycle(cli).boundary(cleanup: true)
        })
        return try await hooks.run(authenticated: false, filePath: filePath, function: function, line: line) { cli, _ in
            let fixture = try CameraDHCPLifecycle(cli)
            let data: Data
            do {
                data = try await fixture.run(mode)
            } catch {
                do { try await fixture.recover() } catch let cleanupError {
                    FileHandle.standardError.write(Data("Camera DHCP cleanup failed: \(cleanupError)\n".utf8))
                }
                throw error
            }
            try data.write(to: CameraDHCPLifecycle.root.appendingPathComponent("observed.json"), options: .withoutOverwriting)
            return try JSONDecoder().decode(Receipt.self, from: data)
        }
        #else
        throw CameraDHCPExchange.Invalid("The isolated camera DHCP fixture requires Linux")
        #endif
    }

    /**
     Enabling an idle dedicated Ethernet port leaves it waiting. Once a client
     obtains a lease the port serves its subnet. Disabling removes the server
     address and stops replies while preserving the unexpired reservation.
     */
    @Test(.enabled(if: fixture == "lease"))
    func `assigns an Ethernet lease and withdraws on disable`() async throws {
        let result = try await exercise(.lease)
        #expect(result.states == ["disabled", "waiting", "serving", "disabled"])
        #expect(result.lease.address == result.client)
        #expect(result.lease == result.retained)
    }

    /**
     An incoming reply from another address server blocks an active camera
     port even while its saved permission remains enabled. A new client
     exchange then obtains its address from the competing server.
     */
    @Test(.enabled(if: fixture == "competition"))
    func `withdraws when another Ethernet address server replies`() async throws {
        let result = try await exercise(.competition)
        #expect(result.states == ["disabled", "waiting", "serving", "blocked", "disabled"])
        #expect(result.competingServer == "192.0.2.1")
        #expect(result.lease == result.retained)
    }

    /** JSON status reports the serving Ethernet address with its actual CIDR prefix. */
    @Test(.enabled(if: fixture == "cidr"))
    func `reports the serving Ethernet address in CIDR notation`() async throws {
        let result = try await exercise(.cidr)
        if result.reportedAddresses != [result.serverCIDR] {
            let address = String(result.serverCIDR.prefix { $0 != "/" })
            try #require(result.reportedAddresses == [address], "Unexpected camera DHCP address mismatch")
        }
        withKnownIssue(
            "[WDY-4493 — Camera DHCP status omits the IPv4 prefix length from JSON](https://linear.app/wendylabsinc/issue/WDY-4493/camera-dhcp-status-omits-the-ipv4-prefix-length-from-json)"
        ) {
            #expect(result.reportedAddresses == [result.serverCIDR])
        }
    }
}
