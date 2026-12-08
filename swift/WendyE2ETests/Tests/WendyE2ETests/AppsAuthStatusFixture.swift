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
        guard
            environmentOverrides.keys.allSatisfy({ key in
                guard let first = key.first,
                    first == "_" || first.isASCII && first.isLetter
                else { return false }
                return key.dropFirst().allSatisfy {
                    $0 == "_" || $0.isASCII && ($0.isLetter || $0.isNumber)
                }
            })
        else { throw WendyOwnedProcessError.invalidArguments }
        // Inherit the resolved native session. cli.env can contain deferred
        // $HOME/$PATH references; replaying it as an exact dictionary loses
        // that resolution. Explicit overrides remain literal argv values.
        let overrides = environmentOverrides.sorted { $0.key < $1.key }.map {
            "\($0.key)=\($0.value)"
        }
        return try await cli.run(
            executable: "/usr/bin/env",
            arguments: overrides + ["wendy", "--json", "auth", "status"],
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
