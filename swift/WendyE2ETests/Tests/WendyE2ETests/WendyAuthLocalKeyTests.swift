import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: authModesLocalTestsSupported, "Requires a local POSIX CLI"))
struct `'wendy auth local-key show'` {
    /** A01. Fresh signed-out CLI processes keep one public identity per config.
     Private bytes are compared only in memory; failures never render those bytes.
     Cloud sign-in preservation is recorded separately in the live lifecycle. */
    @Test(.timeLimit(.minutes(2)))
    func `A01 keeps one local key independently of Cloud sign-in`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            // perRun can share HOME with other suites. Only this unique private
            // config is ever chmod'ed, and it is removed even on assertion errors.
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "auth-modes-a01-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer {
                do { try FileManager.default.removeItem(at: root) } catch {
                    Issue.record(error, "Could not remove the private A01 configs")
                }
            }
            let config = root.appendingPathComponent("primary")
            let first = try await AuthModesDirectCLI.identity(cli, configDirectory: config)
            let second = try await AuthModesDirectCLI.identity(cli, configDirectory: config)
            let sameJSON = first.fullJSON == second.fullJSON
            #expect(sameJSON, "Fresh processes must return equal whole public JSON")
            let other = try await AuthModesDirectCLI.identity(
                cli,
                configDirectory: root.appendingPathComponent("other")
            )
            #expect(first.fingerprint != other.fingerprint)
            #expect(try AuthModesDirectCLI.mode(first) == 0o600)

            let lines = first.publicKey.split(separator: "\n")
            try #require(
                lines.first == "-----BEGIN PUBLIC KEY-----"
                    && lines.last == "-----END PUBLIC KEY-----"
            )
            let der = try #require(Data(base64Encoded: lines.dropFirst().dropLast().joined()))
            let oid = Data([0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x03, 0x12])
            #expect(der.range(of: oid) != nil, "ML-DSA-65 SPKI OID required")
            let publicDER = root.appendingPathComponent("a01-public.der")
            try der.write(to: publicDER)
            defer {
                do { try FileManager.default.removeItem(at: publicDER) } catch {
                    Issue.record(error, "Could not remove the public DER fixture")
                }
            }
            let digestResult = try await cli.run(
                executable: "/usr/bin/openssl",
                arguments: ["dgst", "-sha256", publicDER.path],
                timeoutSeconds: 20,
                recording: .privateCommand
            )
            try AuthModesDirectCLI.requirePublic(
                Data(digestResult.stdout.utf8),
                Data(digestResult.stderr.utf8)
            )
            try digestResult.requireSuccess()
            try #require(!digestResult.timedOut && digestResult.stderr.isEmpty)
            let digest = try #require(
                digestResult.stdout.split(whereSeparator: \.isWhitespace).last
            ).lowercased()
            try #require(digest.count == 64 && digest.allSatisfy(\.isHexDigit))
            #expect(first.fingerprint == "sha256:" + digest)

            let privateURL = URL(fileURLWithPath: first.path)
            let before = try Data(contentsOf: privateURL)
            defer { AuthModesDirectCLI.restorePrivateMode(first) }
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o644],
                ofItemAtPath: first.path
            )
            let refused = try await AuthModesDirectCLI.run(
                cli,
                ["auth", "local-key", "show", "--json"],
                configDirectory: config
            )
            #expect(refused.result.status.isFailure)
            #expect(refused.stdout.isEmpty)
            #expect(WendyE2EShellResult.readableErrorText(refused.stderr).contains("chmod 600"))
            AuthModesDirectCLI.restorePrivateMode(first)
            let recovered = try await AuthModesDirectCLI.identity(cli, configDirectory: config)
            let recoveredJSON = recovered.fullJSON == first.fullJSON
            #expect(recoveredJSON, "Restored identity must retain whole public JSON")
            let recoveredBytes = recovered.stdoutBytes == first.stdoutBytes
            #expect(recoveredBytes, "Restored public stdout must match byte for byte")
            try AuthModesDirectCLI.requireUnchanged(before, at: first.path)
        }
    }
}
