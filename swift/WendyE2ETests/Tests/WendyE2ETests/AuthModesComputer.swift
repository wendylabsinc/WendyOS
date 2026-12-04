import Foundation
import Testing
import WendyE2ETesting

/// A disposable signed-out caller. All commands go through the session's hard
/// watchdog and private recording policy, with an explicit config per caller.
struct AuthModesComputer: Sendable {
    let cli: WendyE2ESession
    let directory: URL
    let name: String
    let address: String
    let identity: AuthModesDirectCLI.PublicIdentity
    let publicExport: URL
    private(set) var commandPrefix: [String] = []
    private(set) var socketPath: String?

    func scoped(prefix: [String] = [], socketPath: String? = nil) -> Self {
        var copy = self
        copy.commandPrefix = prefix
        copy.socketPath = socketPath
        return copy
    }

    static func create(
        cli: WendyE2ESession,
        root: URL,
        name: String,
        address: String,
        prefix: [String] = []
    ) async throws -> Self {
        let directory = root.appendingPathComponent(name)
        try FileManager.default.createDirectory(
            at: directory,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        let config = directory.appendingPathComponent("config.json")
        try Data(#"{"completionPromptDismissed":true}"#.utf8).write(
            to: config,
            options: .withoutOverwriting
        )
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: config.path)
        let identity = try await AuthModesDirectCLI.identity(
            cli,
            configDirectory: directory,
            prefix: prefix
        )
        let output = try await AuthModesDirectCLI.run(
            cli,
            ["--json=false", "auth", "local-key", "show"],
            configDirectory: directory,
            prefix: prefix
        )
        try output.result.requireSuccess()
        try #require(output.stderr.isEmpty && output.stdout.contains(identity.fingerprint))
        let publicExport = directory.appendingPathComponent("public.txt")
        try output.stdoutBytes.write(to: publicExport, options: .withoutOverwriting)
        return Self(
            cli: cli,
            directory: directory,
            name: name,
            address: address,
            identity: identity,
            publicExport: publicExport,
            commandPrefix: prefix
        )
    }

    /// Observe the existing fixture identity without creating or replacing it.
    static func existing(
        cli: WendyE2ESession,
        root: URL,
        name: String,
        address: String
    ) async throws -> Self {
        let directory = root.appendingPathComponent(name)
        let key = directory.appendingPathComponent("local-operator-key.pem")
        let values = try key.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
        try #require(values.isRegularFile == true && values.isSymbolicLink == false)
        let permissions =
            try FileManager.default.attributesOfItem(atPath: key.path)[.posixPermissions]
            as? NSNumber
        try #require(permissions?.intValue == 0o600)
        let before = try Data(contentsOf: key)
        let identity = try await AuthModesDirectCLI.identity(cli, configDirectory: directory)
        try AuthModesDirectCLI.requireUnchanged(before, at: key.path)
        return Self(
            cli: cli,
            directory: directory,
            name: name,
            address: address,
            identity: identity,
            publicExport: root.appendingPathComponent(name + ".public")
        )
    }

    func run(
        _ arguments: [String],
        json: Bool = true,
        device: Bool = true,
        timeoutSeconds: Int = 20
    ) async throws -> AuthModesDirectCLI.Output {
        try await AuthModesDirectCLI.run(
            cli,
            ["--json=" + String(json)] + (device ? ["--device", address] : []) + arguments,
            configDirectory: directory,
            timeoutSeconds: timeoutSeconds,
            prefix: commandPrefix,
            socketPath: socketPath
        )
    }

    static func acceptsDiagnostic(
        _ actual: String,
        expected: String = "",
        connectionNotice: Bool = false,
        address: String
    ) -> Bool {
        let notice =
            address.split(separator: ":").dropLast().joined(separator: ":")
            + " is not enrolled: its identity was not verified against a saved device binding, and this connection is not encrypted.\n"
        return actual == expected || (connectionNotice && actual == notice)
    }

    func success(
        _ arguments: [String],
        json: Bool = true,
        stderr: String = "",
        connectionNotice: Bool = false
    ) async throws -> AuthModesDirectCLI.Output {
        let result = try await run(arguments, json: json)
        try result.result.requireSuccess()
        let diagnosticsMatch = Self.acceptsDiagnostic(
            result.stderr,
            expected: stderr,
            connectionNotice: connectionNotice,
            address: address
        )
        try #require(diagnosticsMatch, "Unexpected CLI diagnostic")
        if json { _ = try AuthModesJSON.object(result.stdout) }
        return result
    }

    func refused(
        _ arguments: [String],
        diagnostic: String
    ) async throws -> AuthModesDirectCLI.Output {
        let result = try await run(arguments)
        try #require(result.result.status.isFailure)
        let expectedRefusal = WendyE2EShellResult.readableErrorText(result.stderr).contains(
            diagnostic
        )
        try #require(expectedRefusal, "Expected a functional refusal, not an unrelated failure")
        return result
    }

    struct Access: Decodable, Equatable {
        let shape: String
        let yourRole: String
        let keylessApps: Bool
    }

    func access(
        shape: String,
        role: String = "",
        keyless: Bool = false,
        display: Bool = false
    ) async throws {
        let connectionNotice = shape == "open" || (keyless && role.isEmpty)
        let result = try await success(["device", "access"], connectionNotice: connectionNotice)
        let object = try #require(
            JSONSerialization.jsonObject(with: result.stdoutBytes) as? [String: Any]
        )
        #expect(Set(object.keys) == ["shape", "yourRole", "keylessApps"])
        let actual = try JSONDecoder().decode(Access.self, from: result.stdoutBytes)
        #expect(actual == Access(shape: shape, yourRole: role, keylessApps: keyless))
        if display {
            let text = try await success(
                ["device", "access"],
                json: false,
                connectionNotice: connectionNotice
            )
            var expected = "Access: " + shape.capitalized + "\n"
            if shape == "closed" {
                expected +=
                    "Keyless apps: " + (keyless ? "on" : "off") + "\nYour role: "
                    + (role.isEmpty ? "none (connected without a key)" : role) + "\n"
            }
            #expect(text.stdout == expected)
        }
    }

    struct Key: Decodable, Equatable, Sendable {
        let fingerprint: String
        let role: String
        let label: String?
        let addedBy: String?
        let thisComputer: Bool?
    }

    func addFromStdin(
        _ teammate: Self,
        role: String,
        label: String,
        timeoutSeconds: Int = 20
    ) async throws -> Key {
        let stdout = try await addFromStdinOutput(
            teammate,
            role: role,
            label: label,
            json: true,
            timeoutSeconds: timeoutSeconds
        )
        _ = try AuthModesJSON.object(String(decoding: stdout, as: UTF8.self))
        return try JSONDecoder().decode(Key.self, from: stdout)
    }

    func addFromStdinOutput(
        _ teammate: Self,
        role: String,
        label: String,
        json: Bool,
        timeoutSeconds: Int = 20
    ) async throws -> Data {
        let input = try Data(contentsOf: teammate.publicExport)
        try AuthModesDirectCLI.requirePublic(input, Data())
        let binary =
            (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin") + "/wendy"
        let arguments = [
            "--json=" + String(json), "--device", address, "device", "keys", "add", "-",
            "--role", role,
            "--label", label,
        ]
        return try await cli.withProcess(
            executable: commandPrefix.first ?? binary,
            arguments: commandPrefix.isEmpty
                ? arguments : Array(commandPrefix.dropFirst()) + [binary] + arguments,
            environment: AuthModesDirectCLI.privateEnvironment(
                cli,
                configDirectory: directory,
                socketPath: socketPath
            ),
            mode: .pipes,
            timeoutSeconds: Double(timeoutSeconds),
            recording: .privateCommand
        ) { process in
            let deadline = ContinuousClock.now.advanced(by: .seconds(timeoutSeconds))
            try await process.write(Array(input), deadline: deadline)
            try await process.closeStdin()
            let exit = try await process.wait(deadline: deadline)
            let stdout = Data(try await process.stdoutSnapshot())
            let stderr = Data(try await process.stderrSnapshot())
            try AuthModesDirectCLI.requirePublic(stdout, stderr)
            guard !exit.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
            let expectedResult = exit.isSuccess && stderr.isEmpty
            try #require(expectedResult, "Public-key stdin import must succeed without diagnostics")
            return stdout
        }
    }

    func keys() async throws -> [Key] {
        struct Inventory: Decodable { let keys: [Key] }
        let output = try await success(["device", "keys", "list"])
        return try JSONDecoder().decode(Inventory.self, from: output.stdoutBytes).keys
    }
}
