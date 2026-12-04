import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy auth status'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy auth status`. The output includes the command
     synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy auth status --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Show current authentication status"))
                #expect(result.stdout.contains("wendy auth status [flags]"))
                #expect(result.stdout.contains("--json"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     With no stored credentials, reports that the user is not logged in,
     exits successfully, emits no stderr, and does not create config
     files. A scripted (non-interactive) invocation auto-enables --json and
     receives the JSON rendering; `--json=false` keeps the human rendering
     with the login hint.
     */
    @Test
    func `prints logged-out status without contacting the cloud`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy auth status") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("\"loggedIn\": false"))
                #expect(result.stderr == "")
            }
            try await cli.sh("wendy auth status --json=false") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Not logged in"))
                #expect(result.stdout.contains("wendy auth login"))
                #expect(result.stderr == "")
            }
            try await cli.sh(
                posix: "test ! -f \"$HOME/.wendy/config.json\"",
                power:
                    "if (Test-Path -LiteralPath (Join-Path $env:HOME '.wendy/config.json')) { throw 'config created' }"
            )
        }
    }

    /**
     With a stored session, reports the cloud identity and account or
     organization summary available locally — as JSON for scripted
     (non-interactive) invocations, as labeled lines with `--json=false`.
     Secrets and private key material are never printed.
     */
    @Test
    func `prints logged-in status from stored credentials`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(
                posix: """
                    mkdir -p "$HOME/.wendy"
                    printf '%s\n' '{"auth":[{"cloudDashboard":"https://fixture.invalid","cloudGRPC":"fixture.invalid:443","certificates":[{"organizationId":42,"userId":"fixture-user"}]}]}' > "$HOME/.wendy/config.json"
                    """,
                power: """
                    New-Item -ItemType Directory -Force -Path (Join-Path $env:HOME '.wendy') | Out-Null
                    Set-Content -LiteralPath (Join-Path $env:HOME '.wendy/config.json') -Value '{"auth":[{"cloudDashboard":"https://fixture.invalid","cloudGRPC":"fixture.invalid:443","certificates":[{"organizationId":42,"userId":"fixture-user"}]}]}'
                    """
            )
            try await cli.sh("wendy auth status") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("\"loggedIn\": true"))
                #expect(result.stdout.contains("\"cloud\": \"https://fixture.invalid\""))
                #expect(result.stdout.contains("\"cloudGrpc\": \"fixture.invalid:443\""))
                #expect(result.stdout.contains("\"userId\": \"fixture-user\""))
                #expect(result.stdout.contains("\"organizationId\": 42"))
                #expect(!result.stdout.lowercased().contains("private key"))
                #expect(result.stderr == "")
            }
            try await cli.sh("wendy auth status --json=false") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Cloud:  https://fixture.invalid"))
                #expect(result.stdout.contains("gRPC: fixture.invalid:443"))
                #expect(result.stdout.contains("User: fixture-user"))
                #expect(result.stdout.contains("Org:  42"))
                #expect(!result.stdout.lowercased().contains("private key"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     Expired, malformed, or incomplete credentials produce an actionable
     status that distinguishes local credential problems from cloud
     connectivity problems.
     */
    @Test(
        .disabled(
            "WDY-1948: auth status does not consistently classify malformed/incomplete certificate material; malformed PEM can be silently ignored."
        )
    )
    func `reports expired or unusable credentials clearly`() async throws {
        // TODO: enable when local credential states are explicit and actionable (WDY-1948).
    }

    /**
     Both status spellings report two saved context names, the current selection,
     endpoint, user, organization, login method and exact certificate validity facts.
     JSON is one complete object. Private key and token sentinel values never appear
     on either stream; inspecting state never edits it or contacts saved endpoints.
     */
    @Test
    func `prints JSON auth status for automation`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.statusJSON
            ) { f in
                var seeded = try f.original
                seeded["future"] = ["unknown": ["keep": 42], "enabled": true] as [String: Any]
                try await f.write(seeded)
                let before = try await f.snapshot()
                for namespace in ["cloud", "auth"] {
                    try f.expectStatus(await f.run(namespace, "status", "--json"))
                    #expect(try await f.snapshot() == before)
                }
            }
        }
    }

    /**
     Human status associates each account with its own context, identity and validity.
     Exactly one context is marked current; the expired account remains visible.
     The same facts appear through cloud status and auth status without exposing
     private keys or tokens, changing configuration or contacting a saved endpoint.
     */
    @Test
    func `identifies saved contexts and certificate validity in human status`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.statusHuman
            ) { f in
                let before = try await f.snapshot()
                for namespace in ["cloud", "auth"] {
                    let result = try await f.run(namespace, "status", "--json=false")
                    var expected: [String] = []
                    for (name, org, validity) in [
                        ("alpha", 41, "✓   Certificate valid until 9999-01-01 00:00 UTC"),
                        ("beta", 73, "✗   Certificate expired on 2001-01-01 00:00 UTC"),
                    ] {
                        expected += [
                            "Context: " + name + (name == "alpha" ? " (current)" : ""),
                            "Cloud:  " + f.url, "  gRPC: " + f.endpoint,
                            "  Identity: fixture:" + name,
                            "  User: " + name + "-user", "  Org:  " + String(org),
                            "  Key:  ECDSA P-256 (OIDC login)", validity,
                        ]
                    }
                    var lines: [String] = []
                    result.stdout.enumerateLines { line, _ in lines.append(line) }
                    #expect(lines == expected, "incorrect human status associations")
                    #expect(try await f.snapshot() == before)
                }
            }
        }
    }

    /**
     Reads the Wendy CLI configuration before performing work that depends on
     user state. Malformed configuration is reported as a configuration error,
     no prompts open, no network connection is attempted, and the original file
     remains byte-for-byte unchanged.
     */
    @Test
    func `reports invalid CLI configuration before acting`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh(
                posix:
                    "mkdir -p \"$HOME/.wendy\"; printf '{ broken\\n' > \"$HOME/.wendy/config.json\"",
                power: """
                    New-Item -ItemType Directory -Force -Path (Join-Path $env:HOME '.wendy') | Out-Null
                    Set-Content -NoNewline -LiteralPath (Join-Path $env:HOME '.wendy/config.json') -Value '{ broken'
                    """
            )
            try await cli.sh("wendy auth status") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("parsing config"))
            }
            try await cli.sh(
                posix: "cat \"$HOME/.wendy/config.json\"",
                power: "Get-Content -Raw -LiteralPath (Join-Path $env:HOME '.wendy/config.json')"
            ) { result in
                #expect(result.stdout.contains("{ broken"))
            }
        }
    }

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy auth status --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
                #expect(result.stderr.contains("--bogus"))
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
            "WDY-1934: 'wendy auth status' silently accepts extra positional arguments because the leaf command has no cobra.NoArgs validator."
        )
    )
    func `rejects undocumented positional arguments`() async throws {
        // TODO: enable when auth status rejects positional arguments (WDY-1934).
    }
}
