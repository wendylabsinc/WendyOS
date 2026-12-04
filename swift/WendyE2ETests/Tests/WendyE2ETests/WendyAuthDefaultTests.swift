import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy auth default'` {
    let scenario = CLIAndAgentScenario()

    /**
     Clearing the current context removes the preference, preserving both named
     accounts, all credentials and unrelated settings. Fresh status reports both
     accounts with neither marked current; a later explicit use still works offline.
     */
    @Test
    func `clears only the selection while retaining both saved accounts`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(cli, legacyBody: LegacyContextCLIAssertions.clear) {
                f in
                let result = try await f.run("auth", "default", "--clear", "--json=false")
                #expect(result.stdout == "✓ Current context cleared.\n")
                var expected = try f.original
                expected.removeValue(forKey: "currentContext")
                try await f.expectConfig(expected)
                let before = try await f.snapshot()
                #expect(
                    try await f.run("auth", "default", "--json=false").stdout
                        == "No current context set.\n"
                )
                try f.expectStatus(await f.run("cloud", "status", "--json"), current: nil)
                #expect(try await f.snapshot() == before)
                #expect(
                    try await f.run("auth", "use", "beta", "--json=false").stdout
                        == "✓ Switched to context \"beta\" (\(f.label("beta"))).\n"
                )
                expected["currentContext"] = "beta"
                try await f.expectConfig(expected)
            }
        }
    }

    /**
     A current pointer whose context is missing is cleared with a warning.
     Only that stale preference changes; credentials survive and a second process
     reports no current context without changing the file again.
     */
    @Test
    func `warns and clears a stale current pointer while preserving accounts`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(cli, legacyBody: LegacyContextCLIAssertions.stale) {
                f in
                var stale = try f.original
                stale["currentContext"] = "removed-account"
                try await f.write(stale)
                let result = try await f.run("auth", "default", "--json=false")
                #expect(
                    result.stdout
                        == "⚠ Current context \"removed-account\" no longer exists; clearing it.\n"
                )
                var expected = try f.original
                expected.removeValue(forKey: "currentContext")
                try await f.expectConfig(expected)
                let before = try await f.snapshot()
                #expect(
                    try await f.run("auth", "default", "--json=false").stdout
                        == "No current context set.\n"
                )
                try f.expectStatus(await f.run("cloud", "status", "--json"), current: nil)
                #expect(try await f.snapshot() == before)
            }
        }
    }

    /**
     **CURRENT OBSERVED FAILURE:** With saved `defaultOrgId: 73`, clearing reports
     success but a fresh process selects beta again. With saved `defaultCloudGRPC`,
     it selects alpha again. This spec is disabled by default. Set
     `WENDY_E2E_KNOWN_CONTEXT_DEFECTS=1` and filter `wendy auth default` to replay
     both retained failing cases.

     Required behavior: clearing leaves neither saved account current in fresh
     default/status processes, even when legacy selection preferences were saved.
     Both accounts, credentials, build-host preference, analytics and unrelated settings
     survive. This specifies public selection behavior without requiring a particular
     representation of cleared or legacy preferences on disk.

     Tracked by [WDY-4299 — wendy auth default --clear silently reselects an account from legacy defaults](https://linear.app/wendylabsinc/issue/WDY-4299/wendy-auth-default-clear-silently-reselects-an-account-from-legacy).
     */
    @Test(
        .disabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_KNOWN_CONTEXT_DEFECTS"] != "1",
            "[WDY-4299 — wendy auth default --clear silently reselects an account from legacy defaults](https://linear.app/wendylabsinc/issue/WDY-4299/wendy-auth-default-clear-silently-reselects-an-account-from-legacy). Replay both cases with WENDY_E2E_KNOWN_CONTEXT_DEFECTS=1."
        )
    )
    func `keeps a cleared selection unset when legacy preferences are saved`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await ContextCLIAssertions.run(cli, legacyBody: LegacyContextCLIAssertions.legacy) {
                f in
                var observations: [(field: String, defaultCleared: Bool, statusCleared: Bool)] = []
                for field in ["defaultOrgId", "defaultCloudGRPC"] {
                    var seeded = try f.original
                    seeded[field] = field == "defaultOrgId" ? 73 : f.endpoint
                    try await f.write(seeded)
                    let before = try await f.snapshot()
                    let result = try await f.run("auth", "default", "--clear", "--json=false")
                    #expect(result.stdout == "✓ Current context cleared.\n")
                    let cleared = try await f.readConfig()
                    for key in try f.original.keys where key != "currentContext" {
                        guard let actual = cleared[key], let expected = seeded[key] else {
                            throw ContextCLIAssertions.Fixture.Failure.changedConfiguration
                        }
                        let matches = try ContextCLIAssertions.Fixture.equalJSON(
                            [key: actual],
                            [key: expected]
                        )
                        try #require(matches, "clear changed preserved field: \(key)")
                    }
                    let after = try await f.snapshot()
                    for (path, contents) in before where path != "config.json" {
                        #expect(after[path] == contents, "clear changed unrelated file")
                    }
                    let saved = try await f.snapshot()
                    let currentDefault = try await f.run("auth", "default", "--json=false")
                    let status = try await f.run("cloud", "status", "--json")
                    let facts = try f.object(Data(status.stdout.utf8))
                    let sessions = try #require(facts["sessions"] as? [[String: Any]])
                    let current = sessions.filter { $0["current"] as? Bool == true }.compactMap {
                        $0["context"] as? String
                    }
                    let legacy = field == "defaultOrgId" ? "beta" : "alpha"
                    let unset = "No current context set.\n"
                    let selected = "Current context: \(legacy) (\(f.label(legacy)))\n"
                    // Keep unexpected accounts, malformed status and state changes outside the
                    // known selection defect; only the final selection observations
                    // qualify for that assertion-level exception.
                    try #require(
                        [unset, selected].contains(currentDefault.stdout),
                        "unexpected default account or diagnostic"
                    )
                    try #require(
                        current.isEmpty || current == [legacy],
                        "unexpected current accounts"
                    )
                    try f.expectStatus(status, current: current.isEmpty ? nil : legacy)
                    observations.append((field, currentDefault.stdout == unset, current.isEmpty))
                    let observationBytes = try JSONSerialization.data(withJSONObject: [
                        "legacyField": field,
                        "freshDefault": currentDefault.stdout.trimmingCharacters(in: .newlines),
                        "freshCurrent": current,
                    ])
                    print(String(decoding: observationBytes, as: UTF8.self))
                    #expect(
                        try await f.snapshot() == saved,
                        "inspection changed saved configuration"
                    )
                }
                for observation in observations {
                    withKnownIssue(
                        "[WDY-4299 — wendy auth default --clear silently reselects an account from legacy defaults](https://linear.app/wendylabsinc/issue/WDY-4299/wendy-auth-default-clear-silently-reselects-an-account-from-legacy)"
                    ) {
                        #expect(
                            observation.defaultCleared && observation.statusCleared,
                            "\(observation.field)"
                        )
                    }
                }
            }
        }
    }
}
