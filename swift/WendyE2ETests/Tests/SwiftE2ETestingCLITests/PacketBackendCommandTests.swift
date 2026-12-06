import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct PacketBackendCommandTests {
    @Test
    func `limits isolated tests to the established allowlist`() {
        #expect(PacketBackendTestContract.allowedTestNames.count == 5)
        #expect(PacketBackendTestContract.allowedTestNames.contains("TestPacketBackendContract"))
        #expect(!PacketBackendTestContract.allowedTestNames.contains("TestAnything"))
    }

    @Test
    func `requires every packet contract and ROS discovery phase`() throws {
        let packetMarkers = PacketBackendTestContract.requiredPassMarkers(
            for: "TestPacketBackendContract"
        )
        #expect(packetMarkers.count == 3)
        try PacketBackendTestContract.validate(
            succeeds: true,
            timedOut: false,
            output: packetMarkers.joined(separator: "\n"),
            testName: "TestPacketBackendContract",
            failureContains: nil
        )

        let discoveryMarkers = PacketBackendTestContract.requiredPassMarkers(
            for: "TestAutomaticROSDiscoveryNeverUsesWirelessPath"
        )
        #expect(discoveryMarkers.count == 4)
        try PacketBackendTestContract.validate(
            succeeds: true,
            timedOut: false,
            output: discoveryMarkers.joined(separator: "\n"),
            testName: "TestAutomaticROSDiscoveryNeverUsesWirelessPath",
            failureContains: nil
        )
    }

    @Test
    func `requires the expected failure marker and diagnostic`() throws {
        try PacketBackendTestContract.validate(
            succeeds: false,
            timedOut: false,
            output:
                "--- FAIL: TestDuplicateCarrierPreservesLiveRoute (0.01s)\nrejected duplicate published a routing link",
            testName: "TestDuplicateCarrierPreservesLiveRoute",
            failureContains: "rejected duplicate published a routing link"
        )
    }

    @Test
    func `requires both wireless mutation cases to fail`() throws {
        let failures = PacketBackendTestContract.requiredFailureMarkers(
            for: "TestAutomaticROSDiscoveryNeverUsesWirelessPath"
        )
        #expect(failures.count == 2)
        try PacketBackendTestContract.validate(
            succeeds: false,
            timedOut: false,
            output: failures.joined(separator: "\n")
                + "\nautomatic discovery emitted RTPS on wireless path",
            testName: "TestAutomaticROSDiscoveryNeverUsesWirelessPath",
            failureContains: "automatic discovery emitted RTPS on wireless path"
        )
        #expect(throws: (any Error).self) {
            try PacketBackendTestContract.validate(
                succeeds: false,
                timedOut: false,
                output: failures[0] + "\nautomatic discovery emitted RTPS on wireless path",
                testName: "TestAutomaticROSDiscoveryNeverUsesWirelessPath",
                failureContains: "automatic discovery emitted RTPS on wireless path"
            )
        }
    }

    @Test
    func `passes parent namespace identities and isolated-test gates to Go`() {
        let environment = PacketBackendTestEnvironment.make(
            host: ["PATH": "/usr/bin", "HOME": "/tmp/e2e"],
            testName: "TestNormalNativeTLSLANDialsLitePeer",
            parentMountNamespace: "mnt:[1]",
            parentNetworkNamespace: "net:[2]",
            parentProcessNamespace: "pid:[3]"
        )

        #expect(environment["PATH"] == "/usr/bin")
        #expect(environment["HOME"] == "/tmp/e2e")
        #expect(environment["WENDY_PACKET_BACKEND_NAMESPACE"] == "1")
        #expect(environment["WENDY_PACKET_PARENT_mnt"] == "mnt:[1]")
        #expect(environment["WENDY_PACKET_PARENT_net"] == "net:[2]")
        #expect(environment["WENDY_PACKET_PARENT_pid"] == "pid:[3]")
        #expect(environment["WENDY_LOCALMESH_ISOLATED_TEST"] == "1")

        let ordinary = PacketBackendTestEnvironment.make(
            host: [:],
            testName: "TestDuplicateCarrierPreservesLiveRoute",
            parentMountNamespace: "mnt:[1]",
            parentNetworkNamespace: "net:[2]",
            parentProcessNamespace: "pid:[3]"
        )
        #expect(ordinary["WENDY_LOCALMESH_ISOLATED_TEST"] == nil)
    }

    @Test
    func `rejects missing markers skips timeouts and unexpected mutation passes`() {
        let invalid: [(Bool, Bool, String, String?)] = [
            (true, false, "--- PASS: TestPacketBackendContract/userspace (0.1s)", nil),
            (true, false, "--- SKIP: TestPacketBackendContract/kernel", nil),
            (true, true, "--- PASS: TestPacketBackendContract/kernel (0.1s)", nil),
            (
                true, false, "--- PASS: TestDuplicateCarrierPreservesLiveRoute (0.1s)",
                "expected regression"
            ),
            (
                false, true,
                "--- FAIL: TestDuplicateCarrierPreservesLiveRoute (0.1s)\nexpected regression",
                "expected regression"
            ),
            (
                false, false,
                "--- FAIL: TestDuplicateCarrierPreservesLiveRoute (0.1s)\nexpected regression\nE2E command timed out after 70 seconds",
                "expected regression"
            ),
            (
                false, false,
                "--- FAIL: TestDuplicateCarrierPreservesLiveRoute (0.1s)\nexpected regression",
                ""
            ),
        ]
        for (succeeds, timedOut, output, failureContains) in invalid {
            let name =
                failureContains == nil
                ? "TestPacketBackendContract" : "TestDuplicateCarrierPreservesLiveRoute"
            #expect(throws: (any Error).self) {
                try PacketBackendTestContract.validate(
                    succeeds: succeeds,
                    timedOut: timedOut,
                    output: output,
                    testName: name,
                    failureContains: failureContains
                )
            }
        }
    }
}
