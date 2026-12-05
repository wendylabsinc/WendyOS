#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    struct WiFiProfileControls {
        @Test func validatesExactObserverSchemaBeforeRetainingOriginalBytes() throws {
            let id = "fade0000-abcd-4123-a456-000000000001"
            let profile = #"{"uuid":"\#(id)","priority":1}"#
            let original =
                #"{"wifiProfiles":"rank-forgotten","sentinelUUID":"\#(id)","peer":\#(profile),"secured":null}"#
            func validate(_ s: String) throws {
                try PrivateWiFiFixture.validateProfiles(Data(s.utf8), step: "rank-forgotten")
            }
            try validate(original)
            for (from, to) in [
                ("{\"wifiProfiles\"", "{\"extra\":1,\"wifiProfiles\""),
                ("{\"uuid\"", "{\"extra\":1,\"uuid\""),
                ("\"uuid\":\"" + id + "\"", "\"uuid\":\"invalid\""),
                ("\"uuid\":\"" + id + "\"", "\"uuid\":\"" + id.uppercased() + "\""),
                (",\"secured\":null", ""), ("\"priority\":1", "\"priority\":1.0"),
                ("\"priority\":1", "\"priority\":true"),
            ] {
                #expect(throws: (any Error).self) {
                    try validate(original.replacingOccurrences(of: from, with: to))
                }
            }
        }
    }
#endif
