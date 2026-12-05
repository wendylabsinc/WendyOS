#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct HTTPAppAddressControlTests {
        @Test func checksReportedDeviceAndHTTPHostAgainstSelectedLANAddress() async throws {
            let fixture = try HTTPAppFixture(device: "192.0.2.17", mode: .prebuiltCompose)
            try await WendyE2ESession.with(.current) { cli in
                let address = try await fixture.verifiedAddress(
                    cli,
                    reportedDevice: "192.0.2.17.:50052",
                    urlHost: "192.0.2.17"
                )
                #expect(address == "192.0.2.17")
                for (agent, http) in [
                    ("192.0.2.18:50052", "192.0.2.17"),
                    ("192.0.2.17", "192.0.2.18"),
                ] {
                    do {
                        _ = try await fixture.verifiedAddress(
                            cli,
                            reportedDevice: agent,
                            urlHost: http
                        )
                        Issue.record("Accepted a detached endpoint outside the selected LAN target")
                    } catch WendyE2EMachineError.commandFailed(_, let command, let status) {
                        #expect(command.contains("_http-app-address"))
                        #expect(status.exitCode == 1)
                    }
                }
            }
        }

        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_SPLIT_LAN_ADDRESS_CONTROL"]
                    == "1",
                "Requires the isolated CLI-side LAN resolver fixture."
            )
        )
        func verifiesSplitHostLANAddressesFromTheCLIMachine() async throws {
            let machine = WendyE2EMachine.cli
            try #require(!machine.isLocal && (machine.os == .macOS || machine.os == .linux))
            let fixture = try HTTPAppFixture(device: "selected.lane.test", mode: .prebuiltCompose)
            try await WendyE2ESession.with(machine) { cli in
                let common = try await fixture.verifiedAddress(
                    cli,
                    reportedDevice: "agent.lane.test.:50052",
                    urlHost: "web.lane.test"
                )
                #expect(common == "192.0.2.11")
                let numeric = try await fixture.verifiedAddress(
                    cli,
                    reportedDevice: "192.0.2.2",
                    urlHost: "web.lane.test"
                )
                #expect(numeric == "192.0.2.2")
                for (agent, http) in [
                    ("mixed.lane.test", "web.lane.test"),
                    ("agent.lane.test", "mixed.lane.test"),
                    ("only-two.lane.test", "only-eleven.lane.test"),
                ] {
                    do {
                        _ = try await fixture.verifiedAddress(
                            cli,
                            reportedDevice: agent,
                            urlHost: http
                        )
                        Issue.record("Accepted a foreign or disjoint CLI-host answer")
                    } catch WendyE2EMachineError.commandFailed(_, _, let status) {
                        #expect(status.exitCode == 1)
                    }
                }
            }
        }
    }
#endif
