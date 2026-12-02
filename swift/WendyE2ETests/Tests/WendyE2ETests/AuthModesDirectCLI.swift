import Foundation
import Testing
import WendyE2ETesting

/// Direct local CLI observations. Process/PTY/Agent lifetime fixtures stay separate.
enum AuthModesDirectCLI {
    struct PublicIdentity: Decodable, Sendable {
        let fingerprint: String
        let publicKey: String
        let path: String
        var fullJSON = Data()
        var stdoutBytes = Data()

        private enum CodingKeys: String, CodingKey {
            case fingerprint, publicKey, path
        }
    }

    enum ObservationError: Error {
        case privateOutput
        case changedIdentity
    }

    struct Output: Sendable {
        let result: WendyE2EShellResult
        let stdoutBytes: Data
        let stderrBytes: Data
        var stdout: String { String(decoding: stdoutBytes, as: UTF8.self) }
        var stderr: String { String(decoding: stderrBytes, as: UTF8.self) }
    }

    // Only the pre-existing unbounded local-key spec uses this capture. The
    // watchdog-bearing Python/Go launches remain there until the harness has a
    // supported per-command deadline. This does not implement a process runner.
    static func run(
        _ cli: WendyE2ESession,
        _ arguments: [String],
        configDirectory: URL
    ) async throws -> Output {
        try #require(cli.machine.isLocal && WendyE2EEnvironment.isolation != .none)
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
            "auth-modes-private-output-" + UUID().uuidString
        )
        try FileManager.default.createDirectory(
            at: directory,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        defer {
            do { try FileManager.default.removeItem(at: directory) } catch {
                Issue.record(error, "Could not remove private CLI capture")
            }
        }
        let stdout = directory.appendingPathComponent("stdout")
        let stderr = directory.appendingPathComponent("stderr")
        for file in [stdout, stderr] {
            try Data().write(to: file)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o600],
                ofItemAtPath: file.path
            )
        }
        let prefix = "env WENDY_CONFIG_DIR=" + AuthModesFixture.quote(configDirectory.path) + " "
        // cli.sh records before calling its body. Redirect BOTH streams before
        // that boundary, including failed commands. No raw file is an artifact.
        let result = try await cli.sh(
            prefix + "wendy " + arguments.map(AuthModesFixture.quote).joined(separator: " ")
                + " > " + AuthModesFixture.quote(stdout.path)
                + " 2> " + AuthModesFixture.quote(stderr.path)
        ) { $0 }
        let out = try Data(contentsOf: stdout)
        let err = try Data(contentsOf: stderr)
        try requirePublic(out, err)
        return Output(
            result: result,
            stdoutBytes: out,
            stderrBytes: err
        )
    }

    static func requirePublic(_ stdout: Data, _ stderr: Data) throws {
        let marker = Data("PRIVATE KEY".utf8)
        guard stdout.range(of: marker) == nil && stderr.range(of: marker) == nil else {
            // No output, captured key or canary is part of the error payload.
            throw ObservationError.privateOutput
        }
    }

    static func identity(
        _ cli: WendyE2ESession,
        configDirectory: URL
    ) async throws -> PublicIdentity {
        try #require(cli.machine.isLocal && WendyE2EEnvironment.isolation != .none)
        let result = try await run(
            cli,
            ["auth", "local-key", "show", "--json"],
            configDirectory: configDirectory
        )
        try result.result.requireSuccess()
        try #require(result.stderr.isEmpty)
        let publicJSON = result.stdoutBytes
        var identity = try JSONDecoder().decode(PublicIdentity.self, from: publicJSON)
        identity.stdoutBytes = publicJSON
        identity.fullJSON = try JSONSerialization.data(
            withJSONObject: JSONSerialization.jsonObject(with: publicJSON),
            options: [.sortedKeys]
        )
        // Never read a private path outside this scenario's explicit config.
        try #require(
            identity.path == configDirectory.appendingPathComponent("local-operator-key.pem").path
        )
        return identity
    }

    static func mode(_ identity: PublicIdentity) throws -> Int {
        let attributes = try FileManager.default.attributesOfItem(atPath: identity.path)
        return try #require(attributes[.posixPermissions] as? NSNumber).intValue & 0o777
    }

    static func requireUnchanged(_ before: Data, at path: String) throws {
        // Do not put either private byte buffer in an assertion/error payload.
        guard try Data(contentsOf: URL(fileURLWithPath: path)) == before else {
            throw ObservationError.changedIdentity
        }
    }

    static func restorePrivateMode(_ identity: PublicIdentity) {
        do {
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o600],
                ofItemAtPath: identity.path
            )
        } catch {
            Issue.record(error, "Could not restore the fixture identity's private mode")
        }
    }
}
