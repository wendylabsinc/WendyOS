import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsArtifactTests {
    /** Real ARM64/tar/OCI bytes and an independent system checksum supply the expected digest. */
    @Test
    func `derives artifact proof from raw OCI bytes and ignores legacy claims`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await AppsOCIFixtureTests.withRealManifest(cli) { bytes, expected in
                let raw = try Self.decode(Self.wire(bytes, reported: expected))
                #expect(AppsArtifact.operation == "artifact-raw")
                #expect(raw.ociManifestBytes == bytes)
                #expect(raw.manifest.ociManifest == bytes.base64EncodedString())
                #expect(raw.computedDigest == expected)
                #expect(raw.manifest.manifestDigest == expected)
                #expect(raw.imageName == "localhost/wendy-release/sh.wendy.e2e.control:release")
                try raw.verifyReleaseDigest(expected)
                for legacy: Any in ["not the checksum", 123, NSNull()] {
                    var value = Self.wire(bytes, reported: expected)
                    value["computedDigest"] = legacy
                    let oldResponse = try Self.decode(value)
                    #expect(oldResponse.computedDigest == expected)
                    #expect(oldResponse.ociManifestBytes == bytes)
                }
            }
        }
    }

    /** A whitespace-only change remains valid OCI JSON but must fail its original byte digest. */
    @Test
    func `rejects altered manifest bytes even when legacy digest agrees`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await AppsOCIFixtureTests.withRealManifest(cli) { bytes, expected in
                let changed = bytes + Data("\n".utf8)
                var value = Self.wire(changed, reported: expected)
                value["computedDigest"] = expected
                #expect(throws: AppsArtifact.Failure.reportedDigestMismatch) {
                    try Self.decode(value)
                }
            }
        }
    }

    /** The registry's claim cannot replace a digest computed from its original response bytes. */
    @Test
    func `rejects a reported digest that does not cover the original bytes`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await AppsOCIFixtureTests.withRealManifest(cli) { bytes, expected in
                let wrong = Self.differentDigest(expected)
                var value = Self.wire(bytes, reported: wrong)
                value["computedDigest"] = wrong
                #expect(throws: AppsArtifact.Failure.reportedDigestMismatch) {
                    try Self.decode(value)
                }
            }
        }
    }

    /** A byte-consistent registry response still has to match the separately observed release. */
    @Test
    func `keeps the independent release digest requirement`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await AppsOCIFixtureTests.withRealManifest(cli) { bytes, expected in
                let artifact = try Self.decode(Self.wire(bytes, reported: expected))
                #expect(throws: AppsArtifact.Failure.releaseDigestMismatch) {
                    try artifact.verifyReleaseDigest(Self.differentDigest(expected))
                }
                try artifact.verifyReleaseDigest(expected)
            }
        }
    }

    /** Missing, null, empty and malformed base64 cannot manufacture a valid artifact observation. */
    @Test
    func `refuses absent or malformed manifest bytes`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await AppsOCIFixtureTests.withRealManifest(cli) { bytes, expected in
                for input: Any in [NSNull(), 123] {
                    var value = Self.wire(bytes, reported: expected)
                    var manifest = try #require(value["manifest"] as? [String: Any])
                    manifest["ociManifest"] = input
                    value["manifest"] = manifest
                    #expect(throws: DecodingError.self) { try Self.decode(value) }
                }
                var missing = Self.wire(bytes, reported: expected)
                var manifest = try #require(missing["manifest"] as? [String: Any])
                manifest.removeValue(forKey: "ociManifest")
                missing["manifest"] = manifest
                #expect(throws: DecodingError.self) { try Self.decode(missing) }
                for encoded in ["", "not base64!", "AA=", "%%%"] {
                    var value = Self.wire(bytes, reported: expected)
                    var manifest = try #require(value["manifest"] as? [String: Any])
                    manifest["ociManifest"] = encoded
                    value["manifest"] = manifest
                    #expect(throws: AppsArtifact.Failure.invalidManifestBytes) {
                        try Self.decode(value)
                    }
                }
            }
        }
    }

    /** Valid base64 carrying malformed/non-image JSON is a fixture failure, not empty proof. */
    @Test
    func `refuses malformed OCI manifest content`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await AppsOCIFixtureTests.withRealManifest(cli) { _, expected in
                for bytes in [Data("not JSON".utf8), Data("{}".utf8), Data([255, 254, 253])] {
                    #expect(throws: AppsArtifact.Failure.invalidOCIManifest) {
                        try Self.decode(Self.wire(bytes, reported: expected))
                    }
                }
            }
        }
    }

    /** Optional private proof stays in place and in memory; no body, identity, path or digest is recorded. */
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_PRIVATE_ARTIFACT_REPLAY"] != nil
        )
    )
    func `checks an optional private receipt without copying or recording its contents`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            do {
                guard
                    let path = ProcessInfo.processInfo.environment[
                        "WENDY_E2E_APPS_PRIVATE_ARTIFACT_REPLAY"
                    ]
                else { throw ControlFailure.privateReplay }
                let url = URL(fileURLWithPath: path)
                let data = try AppsFixtureFiles.withDirectory(
                    cli,
                    path: url.deletingLastPathComponent().path
                ) { try $0.read(url.lastPathComponent) }
                let artifact = try JSONDecoder().decode(AppsArtifact.self, from: data)
                let expected = try await Self.systemDigest(cli, bytes: artifact.ociManifestBytes)
                guard artifact.computedDigest == expected,
                    artifact.manifest.manifestDigest == expected
                else { throw ControlFailure.privateReplay }
            } catch { throw ControlFailure.privateReplay }
        }
    }

    private enum ControlFailure: Error { case independentHash, privateReplay }

    private static func decode(_ value: [String: Any]) throws -> AppsArtifact {
        try JSONDecoder().decode(
            AppsArtifact.self,
            from: JSONSerialization.data(withJSONObject: value)
        )
    }

    private static func wire(_ bytes: Data, reported: String) -> [String: Any] {
        [
            "manifest": [
                "manifestDigest": reported, "ociManifest": bytes.base64EncodedString(),
                "aead": "AEAD_SUITE_AES_256_GCM_CHUNKED", "contentKeyId": "public-control-key-id",
                "blobs": [
                    [
                        "plaintextDigest": "sha256:" + String(repeating: "1", count: 64),
                        "ciphertextDigest": "sha256:" + String(repeating: "2", count: 64),
                        "plaintextSize": "1", "ciphertextSize": "17",
                    ]
                ],
            ],
            "imageName": "localhost/wendy-release/sh.wendy.e2e.control:release",
        ]
    }

    private static func differentDigest(_ digest: String) -> String {
        "sha256:" + String(repeating: digest.last == "0" ? "1" : "0", count: 64)
    }

    private static func systemDigest(_ cli: WendyE2ESession, bytes: Data) async throws -> String {
        let executable = cli.machine.os == .macOS ? "/usr/bin/shasum" : "/usr/bin/sha256sum"
        let arguments = cli.machine.os == .macOS ? ["-a", "256"] : []
        return try await cli.withProcess(
            executable: executable,
            arguments: arguments,
            timeoutSeconds: 10,
            transcriptLimit: 1024,
            recording: .privateCommand
        ) { process in
            let deadline = ContinuousClock.now.advanced(by: .seconds(10))
            try await process.write(Array(bytes), deadline: deadline)
            try await process.closeStdin()
            let exit = try await process.wait(deadline: deadline)
            guard exit.code == 0, exit.signal == 0, !exit.timedOut,
                let digest = String(decoding: try await process.stdoutSnapshot(), as: UTF8.self)
                    .split(whereSeparator: { $0.isWhitespace }).first,
                digest.count == 64
            else { throw ControlFailure.independentHash }
            return "sha256:" + digest
        }
    }
}
