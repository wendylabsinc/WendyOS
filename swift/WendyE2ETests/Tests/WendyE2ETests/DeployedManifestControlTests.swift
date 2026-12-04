import Foundation
import Testing
import WendyE2ETesting

@Suite
struct DeployedManifestControlTests {
    @Test func exactImageOwnershipAndUniqueDigest() throws {
        let ref = "docker.io/library/app:latest"
        let digest = "sha256:" + String(repeating: "a", count: 64)
        let row = "\(ref) media-type \(digest) 22MiB linux/arm64"
        func inspect(_ id: String, _ image: String, _ table: String) throws -> String {
            try SourceBuildFixture.deployedManifest(
                app: "app",
                container: JSONEncoder().encode(["ID": id, "Image": image]),
                images: table
            )
        }
        #expect(try inspect("app", ref, "unrelated media-type d\n" + row) == digest)
        for (id, tag, table) in [
            ("other", ref, row), ("app", "copy", row), ("app", ref, row + "\n" + row),
            ("app", ref, ref),
            ("app", ref, row.replacingOccurrences(of: digest, with: "sha256:bad")),
            ("app", ref, ""),
        ] {
            #expect(throws: AppTerminalError.self) { try inspect(id, tag, table) }
        }
    }

    #if os(macOS) || os(Linux)
        @Test func contentDigestUsesAllBytes() async throws {
            let session = try await WendyE2ESession.begin(for: .current)
            let digest = "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
            try await SourceBuildFixture.requireManifestBytes(
                session,
                bytes: Data("abc".utf8),
                digest: digest
            )
            for bytes in [Data(), Data("abc\n".utf8), Data("ABC".utf8), Data([97, 98, 99, 0])] {
                await #expect(throws: AppTerminalError.self) {
                    try await SourceBuildFixture.requireManifestBytes(
                        session,
                        bytes: bytes,
                        digest: digest
                    )
                }
            }
        }
    #endif
}
