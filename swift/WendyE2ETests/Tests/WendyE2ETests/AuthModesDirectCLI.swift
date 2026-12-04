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
        case timeout
    }

    struct Output: Sendable {
        let result: WendyE2EShellResult
        let stdoutBytes: Data
        let stderrBytes: Data
        var stdout: String { String(decoding: stdoutBytes, as: UTF8.self) }
        var stderr: String { String(decoding: stderrBytes, as: UTF8.self) }
    }

    /// Auth commands always keep streams private at the runner boundary. Only
    /// sanitized bytes reach scenario assertions, even after timeout or failure.
    static func run(
        _ cli: WendyE2ESession,
        _ arguments: [String],
        configDirectory: URL,
        timeoutSeconds: Int = 20,
        prefix: [String] = [],
        socketPath: String? = nil
    ) async throws -> Output {
        try #require(cli.machine.isLocal && WendyE2EEnvironment.isolation != .none)
        let binary =
            (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin") + "/wendy"
        let environment = privateEnvironment(
            cli,
            configDirectory: configDirectory,
            socketPath: socketPath
        )
        let result = try await cli.run(
            executable: prefix.first ?? binary,
            arguments: prefix.isEmpty
                ? arguments : Array(prefix.dropFirst()) + [binary] + arguments,
            environment: environment,
            timeoutSeconds: timeoutSeconds,
            recording: .privateCommand
        )
        let out = Data(result.stdout.utf8)
        let err = Data(result.stderr.utf8)
        try requirePublic(out, err)
        guard !result.timedOut else { throw ObservationError.timeout }
        return Output(result: result, stdoutBytes: out, stderrBytes: err)
    }

    static func privateEnvironment(
        _ cli: WendyE2ESession,
        configDirectory: URL,
        socketPath: String? = nil
    ) -> [String: String] {
        var environment = [
            "HOME": configDirectory.path,
            "WENDY_CONFIG_DIR": configDirectory.path,
            "PATH": ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin",
            "WENDY_ANALYTICS": "false",
            "WENDY_RUN_NO_CLOUD_FALLBACK": "1",
        ]
        if let socketPath { environment["WENDY_AGENT_SOCKET"] = socketPath }
        if let native = cli.env["GOCOVERDIR"] { environment["GOCOVERDIR"] = native }
        return environment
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
        configDirectory: URL,
        prefix: [String] = []
    ) async throws -> PublicIdentity {
        try #require(cli.machine.isLocal && WendyE2EEnvironment.isolation != .none)
        let result = try await run(
            cli,
            ["auth", "local-key", "show", "--json"],
            configDirectory: configDirectory,
            prefix: prefix
        )
        try result.result.requireSuccess()
        try #require(result.stderr.isEmpty)
        let publicJSON = result.stdoutBytes
        _ = try AuthModesJSON.object(result.stdout)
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
