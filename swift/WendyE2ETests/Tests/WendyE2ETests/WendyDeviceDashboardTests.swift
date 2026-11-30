import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device dashboard'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy device dashboard`. The output includes the
     command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device dashboard --help") { result in
                #expect(result.status.isSuccess)
                #expect(
                    result.stdout.contains("Live dashboard showing metrics and logs from a device")
                )
                #expect(result.stdout.contains("wendy device dashboard [flags]"))
                #expect(result.stdout.contains("--app"))
                #expect(result.stdout.contains("--device"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     `--device` selects the target device hostname and skips discovery and
     pickers.
     */
    @Test(
        .disabled(
            "WDY-1952: explicit-target dashboard startup needs a seeded managed agent with telemetry state."
        )
    )
    func `uses explicit device selection without prompting`() async throws {}

    /**
     Without an explicit or configured device in a non-interactive context,
     reports that a device selection is required, emits no prompt escape
     sequences, and performs no device operation.
     */
    @Test
    func `reports missing device selection in non-interactive mode`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device dashboard --app Example") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("no device specified"))
                #expect(!result.stderr.contains("Select a device"))
            }
        }
    }

    /**
     Connection failures, timeouts, and incompatible agent responses produce
     stderr diagnostics and a failure status. Output does not claim that the
     operation succeeded.
     */
    @Test(
        .disabled(
            "WDY-1952: connection and incompatible-RPC failures need controllable seeded managed-agent responses."
        )
    )
    func `reports unreachable devices without partial success`() async throws {}

    /**
     The live dashboard filters request logs to the selected app and shows its
     container CPU and memory. Scrolling, resizing and quitting leave both HTTP
     apps serving from their original processes. The interactive app list then
     stops and starts only the selected app while its peer keeps serving.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled
        && ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"
        && ProcessInfo.processInfo.environment["WENDY_E2E_DASHBOARD_PYTHON"] != nil))
    func `shows a live device dashboard`() async throws {
        let resources = HTTPBuildResources()
        try await HTTPAppFixture.runDirect(managedAfter: { cli, _ in try await resources.clean(cli) }) { cli, _ in
            let python = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_DASHBOARD_PYTHON"])
            try #require(python.hasPrefix("/") && !WendyE2EEnvironment.parallel)
            let quote = HTTPAppFixture.quote
            try await cli.sh("\(quote(python)) -I -c 'import pyte'")
            for key in ["DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_CONFIG", "BUILDX_CONFIG",
                        "BUILDKIT_HOST", "WENDY_BUILDKIT_HOST"] {
                try #require((ProcessInfo.processInfo.environment[key] ?? "").isEmpty)
            }
            try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false) { app in
                try await resources.claim(cli, app: app)
                // A single-container task has the app ID used by the Agent's metric sampler.
                try await cli.sh("""
                    set -eu
                    sed -i '1c FROM \(HTTPAppFixture.prebuiltImage)' \(app.app)/Dockerfile
                    env WENDY_BUILDX_BUILDER=\(app.app) DOCKER_HOST=unix:///run/docker.sock \\
                      XDG_CACHE_HOME="$HOME/cache-\(app.app)" \(app.command) run --prefix \(app.app) \\
                      --builder docker --skip-cloud-registration --detach --no-restart --wait-ready
                    """)
                let first = try await app.response(cli, retryStartup: false)
                try await HTTPAppFixture.withComposeApp(cli: cli) { peer in
                    let other = try await peer.response(cli, retryStartup: false)
                    try #require(first.instance != other.instance)
                    _ = try await peer.requireReplay(cli, containing: other)
                    let recording = try #require(cli.recorder?.testDirectoryPath)
                    let script = HTTPAppFixture.supportDirectory.appendingPathComponent("runtime_dashboard.py").path
                    try await cli.sh("""
                        \(quote(python)) -I \(quote(script)) \(app.app) \(app.port) \(quote(first.instance)) \\
                          \(peer.app) \(peer.port) \(quote(other.instance)) \(quote(recording))
                        """)
                    let restarted = try await app.response(cli, retryStartup: false)
                    let retained = try await peer.response(cli, retryStartup: false)
                    #expect(restarted.instance != first.instance)
                    #expect(retained.instance == other.instance)
                }
            }
        }
    }

    /**
     Without an interactive terminal, reports that the live dashboard requires
     a terminal or suggests machine-readable alternatives.
     */
    @Test(
        .disabled(
            "WDY-1952: terminal capability behavior needs a seeded target plus controlled TTY/non-TTY execution."
        )
    )
    func `reports non-interactive dashboard limitations`() async throws {}

    /**
     Cancelling the dashboard closes log and metric streams and restores
     terminal output.
     */
    @Test(
        .disabled(
            "WDY-1952: dashboard cancellation cleanup needs seeded streams and harness process control."
        )
    )
    func `shuts down cleanly on cancellation`() async throws {}

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device dashboard --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
            }
        }
    }

    /**
     Rejects positional arguments because this command is entirely flag-driven.

     The command reports a usage error instead of treating undocumented input as
     a valid request.
     */
    @Test(
        .disabled(
            "WDY-1934: 'wendy device dashboard' silently accepts positional arguments because the leaf command has no cobra.NoArgs validator."
        )
    )
    func `rejects undocumented positional arguments`() async throws {}
}
