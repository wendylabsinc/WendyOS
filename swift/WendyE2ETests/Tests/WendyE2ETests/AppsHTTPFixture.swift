import Foundation
import WendyE2ETesting

/// Independent workload HTTP observation. Curl retains its own network budgets;
/// the native session owns the outer deadline, cwd/environment and process tree.
enum AppsHTTPFixture {
    static func request(_ cli: WendyE2ESession, url: String) async throws -> WendyE2EShellResult {
        try await cli.run(
            executable: "/usr/bin/env",
            arguments: [
                "curl", "--silent", "--show-error", "--fail",
                "--connect-timeout", "2", "--max-time", "3", "--noproxy", "*", url,
            ],
            timeoutSeconds: 180
        )
    }

    static func response(
        _ cli: WendyE2ESession,
        url: String
    ) async throws -> AppsDeploymentFixture.Response? {
        decode(try await request(cli, url: url))
    }

    static func decode(_ result: WendyE2EShellResult) -> AppsDeploymentFixture.Response? {
        guard result.status.isSuccess else { return nil }
        return try? JSONDecoder().decode(
            AppsDeploymentFixture.Response.self,
            from: Data(result.stdout.utf8)
        )
    }
}
