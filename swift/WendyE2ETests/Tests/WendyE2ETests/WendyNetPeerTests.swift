import Foundation
import Testing
import WendyE2ETesting

@Suite
struct WendyNetPeerTests {
    /// An operator uses a discovered service, stops its app, and still manages the other peer.
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_ISSUED_MESH"] == "true",
            "Requires two enrolled Linux Agents on private Ethernet"
        )
    )
    func `forwards to a discovered Wendy Net publisher and withdraws it while the peer survives`()
        async throws
    {
        let input = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_MESH_INPUT"])
        let driver = HTTPAppFixture.supportDirectory.appendingPathComponent("issued_mesh.py").path
        let artifacts = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
            .testDirectoryPath
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try #require(cli.machine.isLocal && cli.machine.os == .linux)
            let argv = ["python3", "-IB", driver, input, artifacts]
            try await cli.sh(argv.map(LocalCLIAssertions.quote).joined(separator: " ")) { result in
                try result.requireSuccess()
                let proof = try JSONDecoder().decode(Transfer.self, from: Data(result.stdout.utf8))
                #expect(proof.publisher != proof.survivingPeer)
                #expect(proof.publishedPort == 18080)
                #expect(proof.publisherBytes > 0)
                #expect(proof.forwardSHA256 == proof.publisherSHA256)
                #expect(proof.forwardSHA256.count == 64)
                #expect(proof.requestObserved && proof.withdrawn && proof.peerStillRouted)
            }
        }
    }

    private struct Transfer: Decodable {
        let publisher, survivingPeer, forwardSHA256, publisherSHA256: String
        let publishedPort, publisherBytes: Int
        let requestObserved, withdrawn, peerStillRouted: Bool
    }
}
