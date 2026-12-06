import Testing

@testable import SwiftE2ETestingCLI

@Suite struct HTTPAppAddressTests {
    @Test func requiresEveryReportedAddressAndACommonIPv4Answer() throws {
        let target: Set<String> = ["192.0.2.2", "192.0.2.11"]
        #expect(
            try HTTPAppAddressCommand.commonAddress(target: target, agent: target, http: target)
                == "192.0.2.11"
        )
        #expect(
            try HTTPAppAddressCommand.commonAddress(
                target: target,
                agent: target,
                http: ["192.0.2.2"]
            ) == "192.0.2.2"
        )
        let foreign = target.union(["198.51.100.1"])
        let rejected: [(Set<String>, Set<String>)] = [
            (foreign, target), (target, foreign), (["192.0.2.2"], ["192.0.2.11"]),
            ([], target), (target, []),
        ]
        for (agent, http) in rejected {
            #expect(throws: (any Error).self) {
                try HTTPAppAddressCommand.commonAddress(target: target, agent: agent, http: http)
            }
        }
    }
}
