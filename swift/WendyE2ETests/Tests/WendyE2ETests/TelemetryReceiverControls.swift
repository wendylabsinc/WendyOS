import Foundation
import Testing

struct TelemetryReceiverControls {
    @Test func requiresConfiguredIPv4LoopbackAndOwnershipOfEveryMatchingListener() throws {
        let header = "sl local_address rem_address st"
        let ipv4 = "0: 0100007F:4E20 00000000:0000 0A 0 0 0 0 0 123"
        let ipv6 = "1: 00000000000000000000000001000000:4E20 0:0000 0A 0 0 0 0 0 456"
        func verify(_ rows: String, _ other: String, _ env: [String] = ["WENDY_OTEL_PORT=20000"],
                    port: UInt16 = 20000) throws -> [String: String] {
            try TelemetrySDKImage.receiver(port: port, environment: env, descriptors: ["socket:[123]", "socket:[456]"],
                                           ipv4: header + "\n" + rows, ipv6: header + "\n" + other)
        }
        #expect(try verify(ipv4, ipv6) == ["tcp": "123", "tcp6": "456"])
        #expect(try verify(ipv4, "") == ["tcp": "123"])
        for (four, six) in [
            ("", ipv6), (ipv4.replacingOccurrences(of: "0100007F", with: "00000000"), ""),
            (ipv4, ipv6.replacingOccurrences(of: "456", with: "999")),
            (ipv4.replacingOccurrences(of: "0A", with: "01"), ""),
            ("0: incomplete", ""), (ipv4.replacingOccurrences(of: ":4E20", with: ":xxxx"), ""),
        ] {
            #expect(throws: TelemetryStreamSignals.Invalid.self) { try verify(four, six) }
        }
        for env in [[], ["WENDY_OTEL_PORT=20001"], ["WENDY_OTEL_PORT=20000", "WENDY_OTEL_PORT=20000"]] {
            #expect(throws: TelemetryStreamSignals.Invalid.self) { try verify(ipv4, ipv6, env) }
        }
        for port: UInt16 in [80, 50051] {
            #expect(throws: TelemetryStreamSignals.Invalid.self) { try verify(ipv4, ipv6, ["WENDY_OTEL_PORT=\(port)"], port: port) }
        }
    }

    #if canImport(Crypto)
        @Test func rejectsAnAlteredSDKArchive() {
            #expect(throws: TelemetryStreamSignals.Invalid.self) { try TelemetrySDKImage.verifyArchive(Data([0])) }
        }
    #endif

}
