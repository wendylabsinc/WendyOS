import Testing

@Suite
struct ManagedNetworkObservationControlTests {
    @Test
    func `parses canonical IPv4 values and rejects malformed command output`() throws {
        #expect(try ManagedNetworkObservation.parseIPv4("10.22.1.14") == 0x0a16_010e)
        for value in ["10.22.1", "10.22.1.256", "10.022.1.14", "10.22.1.-1", "10.22.1.14.5"] {
            #expect(throws: ManagedNetworkObservation.Failure.self) {
                try ManagedNetworkObservation.parseIPv4(value)
            }
        }
    }

    @Test
    func `uses the shared process birth parser and rejects malformed stat data`() throws {
        var fields = ["S"] + Array(repeating: "0", count: 19)
        fields[19] = "984235"
        let stat = "1452 (shim ) child) " + fields.joined(separator: " ")
        #expect(try HTTPAppFixture.taskStartTicks(stat, pid: 1452) == 984235)
        for invalid in [
            "1452 shim S 1", "1452 (shim) S",
            "1452 (shim) S \(Array(repeating: "0", count: 19).joined(separator: " "))",
        ] {
            #expect(throws: AppTerminalError.self) {
                try HTTPAppFixture.taskStartTicks(invalid, pid: 1452)
            }
        }
    }
}
