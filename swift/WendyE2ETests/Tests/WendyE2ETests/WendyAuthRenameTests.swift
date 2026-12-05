import Testing
import WendyE2ETesting

@Suite
struct `'wendy auth rename'` {
    let scenario = CLIAndAgentScenario()

    /**
     Renaming the current context changes its name and current pointer together.
     Credentials and unrelated preferences remain intact, and fresh status and default
     processes identify the renamed account without contacting saved endpoints.
     */
    @Test
    func `renames the current context and keeps its identity selected`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.renameCurrent
            ) { f in
                for arguments in [["alpha", "primary"], ["primary"]] {
                    try await f.write(f.original)
                    let result = try await f.run(["auth", "rename"] + arguments + ["--json=false"])
                    #expect(result.stdout == "✓ Renamed context \"alpha\" to \"primary\".\n")
                    var expected = try f.original
                    var accounts = try #require(expected["auth"] as? [[String: Any]])
                    accounts[0]["name"] = "primary"
                    expected["auth"] = accounts
                    expected["currentContext"] = "primary"
                    try await f.expectConfig(expected)
                    let before = try await f.snapshot()
                    try f.expectStatus(
                        await f.run("cloud", "status", "--json"),
                        current: "primary",
                        names: ["primary", "beta"]
                    )
                    #expect(
                        try await f.run("auth", "default", "--json=false").stdout
                            == "Current context: primary (\(f.label("alpha")))\n"
                    )
                    #expect(try await f.snapshot() == before)
                }
            }
        }
    }

    /**
     An explicit rename of another context changes that name only. The current
     account, both credential records and unrelated preferences are preserved.
     */
    @Test
    func `renames a noncurrent context without switching accounts`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.renameOther
            ) { f in
                let result = try await f.run("auth", "rename", "beta", "secondary", "--json=false")
                #expect(result.stdout == "✓ Renamed context \"beta\" to \"secondary\".\n")
                var expected = try f.original
                var accounts = try #require(expected["auth"] as? [[String: Any]])
                accounts[1]["name"] = "secondary"
                expected["auth"] = accounts
                try await f.expectConfig(expected)
                let before = try await f.snapshot()
                try f.expectStatus(
                    await f.run("cloud", "status", "--json"),
                    names: ["alpha", "secondary"]
                )
                #expect(
                    try await f.run("auth", "default", "--json=false").stdout
                        == "Current context: alpha (\(f.label("alpha")))\n"
                )
                #expect(try await f.snapshot() == before)
            }
        }
    }

    /**
     A context cannot take an existing name. The error identifies the collision
     and preserves the configuration bytes and current selection.
     */
    @Test
    func `rejects a name collision without modifying either account`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(
                cli,
                legacyBody: LegacyContextCLIAssertions.collision
            ) { f in
                let before = try await f.snapshot()
                let result = try await f.run(
                    "auth",
                    "rename",
                    "alpha",
                    "beta",
                    "--json=false",
                    exit: 1
                )
                #expect(result.stderr.contains("a context named \"beta\" already exists"))
                #expect(try await f.snapshot() == before)
            }
        }
    }
}
