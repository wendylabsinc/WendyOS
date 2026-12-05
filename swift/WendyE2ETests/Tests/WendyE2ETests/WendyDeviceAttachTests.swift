import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device attach'` {
    /**
     An attached command sees the app's manifest settings and injected identity.
     A per-run override changes just its key. Deploying the same manifest again
     without the flag restores the default in both the command and the service.
     */
    @Test(.enabled(if: directHTTPAppTestsEnabled))
    func `inspects effective app settings across a per-run override and its removal`() async throws
    {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withProject(
                cli: cli,
                imageMayBeImported: false,
                mode: .prebuiltCompose
            ) { app in
                let manifest = "1.2.3"
                let override = "2.3.4"
                try await app.setVersion(cli, manifest)
                let inspect = """
                    import os
                    print(os.environ['WENDY_APP_ID'], os.environ['E2E_HTTP_VERSION'], os.environ['E2E_HTTP_PORT'])
                    """
                for setting in [nil, override, nil] {
                    let expected = setting ?? manifest
                    try await app.deploy(
                        cli,
                        expectedVersion: expected,
                        environment: setting.map { ["E2E_HTTP_VERSION": $0] } ?? [:]
                    )
                    let result = try await attach(cli, app: app, python: inspect)
                    #expect(result.exitCode == 0)
                    #expect(result.stdout == "\(app.app) \(expected) \(app.port)\n")
                }
            }
        }
    }

    /**
     A failing command prints its output and reports its remote exit code.
     The HTTP service in the same app continues to answer from the same process.
     */
    @Test(.enabled(if: directHTTPAppTestsEnabled))
    func `reports a failed attached command while the original app keeps serving`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                let before = try await app.response(cli, retryStartup: false)
                let marker = "diagnostic-" + UUID().uuidString.lowercased()
                let result = try await attach(
                    cli,
                    app: app,
                    python: """
                        import os
                        print('\(marker)', os.environ['WENDY_APP_ID'], flush=True)
                        raise SystemExit(7)
                        """
                )
                #expect(result.exitCode > 0)
                #expect(result.stdout == "\(marker) \(app.app)\n")
                #expect(
                    WendyE2EShellResult.readableErrorText(result.stderr).split(separator: "\n")
                        .first
                        == "remote process exited with code 7"
                )
                let after = try await app.response(cli, retryStartup: false)
                #expect(after.instance == before.instance)
                #expect(after.requests > before.requests)
            }
        }
    }

    /**
     An interactive shell receives keyboard input and observes terminal resizes.
     Sending EOF returns the user to the original terminal while the same HTTP
     app process continues serving requests.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled))
    func `uses an interactive terminal in the serving app`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try #require(!WendyE2EEnvironment.parallel)
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                let before = try await app.response(cli, retryStartup: false)
                #if os(macOS) || os(Linux)
                    try await AppAttachTerminal.inspect(cli, app: app)
                #else
                    throw AppTerminalError(
                        "Managed interactive attach requires a Linux CLI and Agent"
                    )
                #endif
                let after = try await app.response(cli, retryStartup: false)
                #expect(after.instance == before.instance)
                #expect(after.requests > before.requests)
            }
        }
    }

    private struct AttachResult {
        let exitCode: Int
        let stdout: String
        let stderr: String
    }

    private func attach(
        _ cli: WendyE2ESession,
        app: HTTPAppFixture,
        python: String
    ) async throws -> AttachResult {
        let result = try await cli.run(
            executable: "/usr/bin/env",
            arguments: [
                "WENDY_RUN_NO_CLOUD_FALLBACK=1", "wendy", "--json", "--device", app.device,
                "device", "attach", app.app, "--", "python3", "-c", python,
            ],
            timeoutSeconds: 30,
            requireUTF8: true
        )
        try #require(!result.timedOut)
        return AttachResult(
            exitCode: try #require(result.status.exitCode),
            stdout: result.normalizedStdout,
            stderr: result.normalizedStderr
        )
    }
}
