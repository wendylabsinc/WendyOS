import Testing

/// Native-tool formatting controls only; the captured control service was not a
/// Wendy Agent. Live A20 must independently resolve its actual producer.
struct AuthModesAvahiControls {
    private let answer =
        #"=;client0;IPv4;Auth\032Native\059\032Sample;_authmodes-control._tcp;local;auth-a20-agent.local;192.0.2.1;31000;"literal=one;two" "tag=probe value""#

    @Test
    func `native Avahi records bind instance interface SRV and quoted TXT`() throws {
        let result = try AuthModesDiscovery.avahiService(
            answer,
            instance: "Auth Native; Sample",
            interface: "client0",
            address: "192.0.2.1",
            serviceType: "_authmodes-control._tcp"
        )
        #expect(result.instance == "Auth Native; Sample")
        #expect(result.host == "auth-a20-agent.local" && result.port == 31000)
        #expect(result.txt == ["literal": "one;two", "tag": "probe value"])
        for invalid in [
            "", answer + "\n" + answer,
            answer.replacing("client0", with: "auth0"),
            answer.replacing("192.0.2.1", with: "192.0.2.2"),
            answer.replacing("Auth\\032Native", with: "Other\\032Native"),
            answer.replacing("31000", with: "not-a-port"),
            answer + "\nwarning: unrelated",
            answer + " \"tag=duplicate\"",
        ] {
            #expect(throws: (any Error).self) {
                try AuthModesDiscovery.avahiService(
                    invalid,
                    instance: "Auth Native; Sample",
                    interface: "client0",
                    address: "192.0.2.1",
                    serviceType: "_authmodes-control._tcp"
                )
            }
        }
    }
}
