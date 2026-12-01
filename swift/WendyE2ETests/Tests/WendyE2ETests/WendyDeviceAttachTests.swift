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
    @Test(
        .enabled(
            if: managedHTTPAppTestsEnabled
                && ProcessInfo.processInfo.environment["WENDY_E2E_DASHBOARD_PYTHON"] != nil
        )
    )
    func `uses an interactive terminal in the serving app`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            let python = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_DASHBOARD_PYTHON"]
            )
            try #require(python.hasPrefix("/") && !WendyE2EEnvironment.parallel)
            try await HTTPAppFixture.withComposeApp(cli: cli) { app in
                let before = try await app.response(cli, retryStartup: false)
                let recording = try #require(cli.recorder?.testDirectoryPath)
                let driver = HTTPAppFixture.supportDirectory.appendingPathComponent(
                    "interactive_attach.py"
                ).path
                let args = [python, "-I", driver, app.app, before.instance, recording]
                try await cli.sh(args.map(HTTPAppFixture.quote).joined(separator: " "))
                let after = try await app.response(cli, retryStartup: false)
                #expect(after.instance == before.instance)
                #expect(after.requests > before.requests)
            }
        }
    }

    private struct AttachResult: Decodable {
        let exitCode: Int
        let stdout: String
        let stderr: String
    }

    private func attach(
        _ cli: WendyE2ESession,
        app: HTTPAppFixture,
        python: String
    ) async throws -> AttachResult {
        // The CLI allocates the app-side PTY. Only a completed child supplies
        // an exit code and output. subprocess.run kills and reaps it on timeout.
        // Text mode normalizes the remote terminal's line endings.
        let bounded = """
            import json, subprocess, sys
            result = subprocess.run(sys.argv[1:], stdin=subprocess.DEVNULL, timeout=30,
                                    capture_output=True, encoding='utf-8')
            if result.returncode < 0:
                sys.exit(f'attach CLI terminated by signal {-result.returncode}')
            print(json.dumps(dict(exitCode=result.returncode, stdout=result.stdout, stderr=result.stderr)))
            """
        let args = [
            "wendy", "--json", "--device", app.device, "device", "attach", app.app, "--", "python3",
            "-c", python,
        ]
        let command = ([bounded] + args).map(LocalCLIAssertions.quote).joined(separator: " ")
        return try await cli.sh("env WENDY_RUN_NO_CLOUD_FALLBACK=1 python3 -I -c " + command) {
            wrapper in
            try wrapper.requireSuccess()
            return try JSONDecoder().decode(AttachResult.self, from: Data(wrapper.stdout.utf8))
        }
    }
}
