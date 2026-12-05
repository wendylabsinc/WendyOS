import Foundation
import Testing
import WendyE2ETesting

/// Local projection/paging controls, not authenticated Cloud acceptance results.
@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsSelectionStateTests {
    /** A completed empty read is distinct from an absent or failed observation. */
    @Test
    func `accepts complete empty reads without trusting legacy counts`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            for frames in [[Self.frame(total: 0)], []] {
                var evidence = Self.evidence(deployments: [Self.page(frames: frames)])
                evidence["deploymentCount"] = 99
                evidence["assignmentCount"] = 99
                let result = try await Self.capture(cli, evidence)
                let state = try Self.read(result)
                #expect(AppsSelectionState.operation == "selection-state-raw")
                #expect(state.deploymentCount == 0)
                #expect(state.assignmentCount == 0)
            }
        }
    }

    /** Every stream frame and offset page contributes; the request must include removed rows. */
    @Test
    func `counts deployment rows across frames and later pages`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let evidence = Self.evidence(deployments: [
                Self.page(frames: [
                    Self.frame(total: 3, rows: [Self.deployment("first")]),
                    Self.frame(total: 3, rows: [Self.deployment("second")]),
                ]),
                Self.page(
                    offset: 2,
                    frames: [
                        Self.frame(total: 3, rows: [Self.deployment("removed-control")])
                    ]
                ),
            ])
            let state = try Self.read(await Self.capture(cli, evidence))
            #expect(state.deploymentCount == 3)
            #expect(state.assignmentCount == 0)
        }
    }

    /** An empty first device page still requires following its continuation token. */
    @Test
    func `counts an assignment on a later device state page`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let evidence = Self.evidence(devices: [
                Self.devices(next: "next"),
                Self.devices(token: "next", rows: [Self.device("control-asset")]),
            ])
            let state = try Self.read(await Self.capture(cli, evidence))
            #expect(state.deploymentCount == 0)
            #expect(state.assignmentCount == 1)
        }
    }

    /** A zero-row page cannot finish before its own or an earlier frame's advertised total. */
    @Test
    func `rejects empty or missing pages before the deployment total`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let first = Self.page(frames: [
                Self.frame(total: 3, rows: [Self.deployment("one"), Self.deployment("two")])
            ])
            let cases = [
                [Self.page(frames: [Self.frame(total: 1)])],
                [first],
                [first, Self.page(offset: 2, frames: [Self.frame(total: 3)])],
                [first, Self.page(offset: 2, frames: [])],
                [],
            ]
            for pages in cases {
                let result = try await Self.capture(cli, Self.evidence(deployments: pages))
                #expect(throws: AppsSelectionState.Failure.incompleteDeployments) {
                    try Self.read(result)
                }
            }
        }
    }

    /** Scope, removed-row inclusion, offsets and stable totals remain independent requirements. */
    @Test
    func `refuses wrong scope and inconsistent deployment evidence`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            var omittedRemoved = Self.page()
            omittedRemoved["includeRemoved"] = false
            let cases = [
                Self.evidence(deployments: [omittedRemoved]),
                Self.evidence(deployments: [Self.page(offset: 1)]),
                Self.evidence(deployments: [Self.page(frames: [Self.frame(total: -1)])]),
                Self.evidence(deployments: [
                    Self.page(frames: [
                        Self.frame(total: 0), Self.frame(total: 1, rows: [Self.deployment("one")]),
                    ])
                ]),
                Self.evidence(deployments: [
                    Self.page(frames: [
                        Self.frame(total: 0, rows: [Self.deployment("one")])
                    ])
                ]),
                Self.evidence(deployments: [
                    Self.page(frames: [
                        Self.frame(total: 1, rows: [Self.deployment("one", app: "other-app")])
                    ])
                ]),
                Self.evidence(devices: [Self.devices(rows: [Self.device("one", app: "other-app")])]
                ),
            ]
            for evidence in cases {
                let result = try await Self.capture(cli, evidence)
                #expect(throws: AppsSelectionState.Failure.self) { try Self.read(result) }
            }
            let result = try await Self.capture(cli, Self.evidence())
            #expect(throws: AppsSelectionState.Failure.wrongScope) {
                try AppsSelectionState.read(
                    result,
                    organization: "other-organization",
                    app: Self.app
                )
            }
        }
    }

    /** Repeated, missing or out-of-order tokens cannot manufacture a complete device-state read. */
    @Test
    func `rejects incomplete or repeated device page continuations`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let cases = [
                [Self.devices(next: "next")],
                [Self.devices(next: "next"), Self.devices(token: "next", next: "next")],
                [Self.devices(next: "next"), Self.devices(token: "wrong")],
                [Self.devices(), Self.devices(token: "unrequested")],
                [],
            ]
            for pages in cases {
                let result = try await Self.capture(cli, Self.evidence(devices: pages))
                #expect(throws: AppsSelectionState.Failure.self) { try Self.read(result) }
            }
        }
    }

    /** Missing and malformed raw arrays stay failures even if old adapter counts claim zero. */
    @Test
    func `requires raw evidence rather than accepting legacy zero counts`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            var missing = Self.evidence()
            missing.removeValue(forKey: "devicePages")
            var null = Self.evidence()
            null["deploymentPages"] = NSNull()
            let legacy: [String: Any] = ["deploymentCount": 0, "assignmentCount": 0]
            for evidence in [missing, null, legacy] {
                let result = try await Self.capture(cli, evidence)
                #expect(throws: DecodingError.self) { try Self.read(result) }
            }
        }
    }

    /** Real command refusal and elapsed deadline remain red before otherwise valid JSON is decoded. */
    @Test
    func `rejects failed and timed out reads even with complete JSON output`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let good = try await Self.capture(cli, Self.evidence())
            #expect(try Self.read(good).deploymentCount == 0)
            let failed = try await AppsDeploymentFixture.command(
                cli,
                "cat selection.json; printf 'ordinary read failed\\n' >&2; exit 23",
                timeoutSeconds: 5
            )
            #expect(failed.status.exitCode == 23)
            #expect(!failed.timedOut)
            #expect(failed.stdout == good.stdout)
            #expect(failed.stderr == "ordinary read failed\n")
            #expect(throws: WendyE2EMachineError.self) { try Self.read(failed) }

            _ = try await AppsSmallLayoutFixture.tool(cli, "mkfifo", ["selection.fifo"])
            let timed = try await AppsDeploymentFixture.command(
                cli,
                "cat selection.json; cat selection.fifo",
                timeoutSeconds: 1
            )
            #expect(timed.status.exitCode == 124)
            #expect(timed.timedOut)
            #expect(timed.stdout == good.stdout)
            #expect(throws: WendyE2EMachineError.self) { try Self.read(timed) }
            let cleanup = try await cli.run(
                executable: "/bin/rm",
                arguments: ["selection.fifo"],
                timeoutSeconds: 5
            )
            try cleanup.requireSuccess()
        }
    }

    private static let app = "sh.wendy.e2e.selection-control"
    private static let organization = "selection-control-organization"

    private static func read(_ result: WendyE2EShellResult) throws -> AppsSelectionState {
        try AppsSelectionState.read(result, organization: organization, app: app)
    }

    private static func capture(
        _ cli: WendyE2ESession,
        _ evidence: [String: Any]
    ) async throws -> WendyE2EShellResult {
        let setup = try await cli.run(executable: "/bin/pwd", arguments: [], timeoutSeconds: 5)
        try setup.requireSuccess()
        let data = try JSONSerialization.data(withJSONObject: evidence, options: [.sortedKeys])
        try AppsFixtureFiles.withRoot(cli) { try $0.overwrite(data, to: "selection.json") }
        return try await cli.run(
            executable: "/bin/cat",
            arguments: ["selection.json"],
            timeoutSeconds: 5
        )
    }

    private static func evidence(
        deployments: [[String: Any]] = [page()],
        devices: [[String: Any]] = [devices()]
    ) -> [String: Any] {
        [
            "organizationId": organization, "appId": app,
            "deploymentPages": deployments, "devicePages": devices,
        ]
    }

    private static func page(
        offset: Int = 0,
        frames: [[String: Any]] = [frame(total: 0)]
    ) -> [String: Any] {
        ["offset": offset, "limit": 2, "includeRemoved": true, "frames": frames]
    }

    private static func frame(total: Int, rows: [[String: Any]] = []) -> [String: Any] {
        ["total": total, "deployments": rows]
    }

    private static func deployment(_ id: String, app: String = app) -> [String: Any] {
        ["id": id, "organizationId": organization, "appId": app]
    }

    private static func devices(
        token: String = "",
        next: String = "",
        rows: [[String: Any]] = []
    ) -> [String: Any] {
        ["pageToken": token, "nextPageToken": next, "rows": rows]
    }

    private static func device(_ asset: String, app: String = app) -> [String: Any] {
        ["assetId": asset, "appId": app]
    }
}
