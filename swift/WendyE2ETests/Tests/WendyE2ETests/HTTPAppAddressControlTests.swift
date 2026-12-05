#if os(macOS) || os(Linux)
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
    }
#endif
