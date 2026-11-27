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
    @Test(.enabled(if: httpAppTestsEnabled))
    func `inspects effective app settings across a per-run override and its removal`() async throws
    {
        try await HTTPAppFixture.scenario().run { cli, _ in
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
                    #expect(result.status.isSuccess)
                    #expect(result.normalizedStdout == "\(app.app) \(expected) \(app.port)\n")
                }
            }
        }
    }

    /**
     A failing command prints its output and reports its remote exit code.
     The HTTP service in the same app continues to answer from the same process.
     */
    @Test(.enabled(if: httpAppTestsEnabled))
    func `reports a failed attached command while the original app keeps serving`() async throws {
        try await HTTPAppFixture.scenario().run { cli, _ in
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                let before = try await app.response(cli, retryStartup: false)
                let marker = "diagnostic-" + UUID().uuidString.lowercased()
                let result = try await attach(
                    cli,
                    app: app,
                    python: "print('\(marker)', flush=True)\nraise SystemExit(7)"
                )
                #expect(result.status.isFailure)
                #expect(result.normalizedStdout == marker + "\n")
                #expect(
                    result.readableStderr.split(separator: "\n").first
                        == "remote process exited with code 7"
                )
                let after = try await app.response(cli, retryStartup: false)
                #expect(after.instance == before.instance)
                #expect(after.requests > before.requests)
            }
        }
    }

    private func attach(
        _ cli: WendyE2ESession,
        app: HTTPAppFixture,
        python: String
    ) async throws -> WendyE2EShellResult {
        // Attach allocates the app-side PTY. This command takes no input. Keep
        // stdout and the CLI's local error channel separate, and reap the exact
        // CLI child on timeout before the fixture tears down the app.
        let bounded = """
            import subprocess, sys
            result = subprocess.run(sys.argv[1:], stdin=subprocess.DEVNULL, timeout=30)
            sys.exit(result.returncode)
            """
        let args = [
            "wendy", "--json", "--device", app.device, "device", "attach", app.app, "--", "python3",
            "-c", python,
        ]
        let command = ([bounded] + args).map(LocalCLIAssertions.quote).joined(separator: " ")
        return try await cli.sh("env WENDY_RUN_NO_CLOUD_FALLBACK=1 python3 -I -c " + command) { $0 }
    }
}
