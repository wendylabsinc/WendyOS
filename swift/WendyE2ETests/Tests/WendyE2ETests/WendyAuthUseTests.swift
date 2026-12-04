import Testing
import WendyE2ETesting

@Suite
struct `'wendy auth use'` {
    let scenario = CLIAndAgentScenario()

    /**
     Selects the named account even when another account uses the same Cloud endpoint.
     Each fresh CLI process sees the selection; switching changes only the current
     context pointer and preserves every credential, build-host preference and analytics setting.
     No configured Cloud, Auth or PKI endpoint is contacted.
     */
    @Test
    func `persists a named selection between accounts at the same endpoint`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(cli, legacyBody: LegacyContextCLIAssertions.select) {
                f in
                for name in ["beta", "alpha", "beta"] {
                    var expected = try f.original
                    expected["currentContext"] = name
                    let result = try await f.run("auth", "use", name, "--json=false")
                    #expect(
                        result.stdout == "✓ Switched to context \"\(name)\" (\(f.label(name))).\n"
                    )
                    try await f.expectConfig(expected)
                    let saved = try await f.snapshot()
                    try f.expectStatus(await f.run("cloud", "status", "--json"), current: name)
                    #expect(
                        try await f.run("auth", "default", "--json=false").stdout
                            == "Current context: \(name) (\(f.label(name)))\n"
                    )
                    #expect(try await f.snapshot() == saved, "read-only follow-up mutated config")
                }
            }
        }
    }

    /**
     An unknown name reports the locally stored choices and the login command for
     adding another account. It fails without changing configuration or querying Cloud.
     */
    @Test
    func `rejects an unknown selector without changing saved contexts`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(cli, legacyBody: LegacyContextCLIAssertions.unknown)
            { f in
                let before = try await f.snapshot()
                let result = try await f.run(
                    "auth",
                    "use",
                    "missing-account",
                    "--json=false",
                    exit: 1
                )
                for text in [
                    "no auth session matches \"missing-account\"", "Sessions stored here:",
                    f.label("alpha"), f.label("beta"), "wendy auth login",
                    "does not query the cloud",
                ] {
                    #expect(result.stderr.contains(text), "missing actionable selector guidance")
                }
                #expect(try await f.snapshot() == before)
            }
        }
    }

    /**
     An endpoint shared by two saved accounts is ambiguous. The error identifies
     both candidates and leaves all saved state byte-for-byte unchanged.
     */
    @Test
    func `rejects an ambiguous shared endpoint without choosing an account`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.ambiguous
            ) { f in
                let before = try await f.snapshot()
                let result = try await f.run("auth", "use", f.endpoint, "--json=false", exit: 1)
                for text in ["matches multiple sessions", f.label("alpha"), f.label("beta")] {
                    #expect(result.stderr.contains(text), "missing ambiguity detail")
                }
                #expect(try await f.snapshot() == before)
            }
        }
    }

    /**
     An incomplete context cannot become current. The error names it and tells
     the user to log in again, without contacting any saved endpoint or changing state.
     */
    @Test
    func `rejects a named context without a certificate`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.incomplete
            ) { f in
                var incomplete = try f.original
                var accounts = try #require(incomplete["auth"] as? [[String: Any]])
                accounts[1].removeValue(forKey: "certificates")
                incomplete["auth"] = accounts
                try await f.write(incomplete)
                let before = try await f.snapshot()
                let result = try await f.run("auth", "use", "beta", "--json=false", exit: 1)
                #expect(result.stderr.contains("auth context \"beta\" has no certificates"))
                #expect(result.stderr.contains("wendy auth login"))
                #expect(try await f.snapshot() == before)
            }
        }
    }

    /**
     Without an argument, scripted use fails promptly with a request for a
     context name. No picker opens, no saved endpoint is contacted and no state changes.
     */
    @Test
    func `requires a context name without an interactive terminal`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.noninteractive
            ) { f in
                let before = try await f.snapshot()
                let result = try await f.run("auth", "use", "--json=false", exit: 1)
                #expect(
                    result.stderr.contains("provide a context name when not running interactively")
                )
                #expect(try await f.snapshot() == before)
            }
        }
    }
}
