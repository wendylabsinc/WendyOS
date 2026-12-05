import Testing
import WendyE2ETesting

/// Auth-status output stays private; commands use only the session's native
/// account references and explicit environment overrides, never copied secrets.
enum AppsAuthStatusFixture {
    static func request(
        _ cli: WendyE2ESession,
        environmentOverrides: [String: String] = [:],
        timeoutSeconds: Int = 180
    ) async throws -> WendyE2EShellResult {
        try #require((1...600).contains(timeoutSeconds))
        var environment: [String: String]?
        if !environmentOverrides.isEmpty {
            var selected = cli.env
            selected.merge(environmentOverrides) { _, value in value }
            environment = selected
        }
        return try await cli.run(
            executable: "/usr/bin/env",
            arguments: ["wendy", "--json", "auth", "status"],
            environment: environment,
            timeoutSeconds: timeoutSeconds,
            recording: .privateCommand
        )
    }

    static func read(
        _ cli: WendyE2ESession,
        environmentOverrides: [String: String] = [:],
        timeoutSeconds: Int = 180
    ) async throws -> WendyE2EShellResult {
        let result = try await request(
            cli,
            environmentOverrides: environmentOverrides,
            timeoutSeconds: timeoutSeconds
        )
        // Match the existing private succeed path without operand capture of
        // credential-bearing stdout, stderr or parsed auth dictionaries.
        guard result.status.isSuccess else {
            throw AppsDeploymentFixture.Prerequisite(
                description: "Private command failed (\(result.status))"
            )
        }
        return result
    }
}
