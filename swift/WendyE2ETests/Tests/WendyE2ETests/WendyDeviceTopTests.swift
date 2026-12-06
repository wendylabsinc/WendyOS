import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device top'` {
    /**
     Piped plain snapshots show the owned Compose group and its two services.
     JSON reports their aggregate. Both reflect the guest's kernel counters and
     the real task inventory before stop, while stopped, and after both HTTP
     services return from fresh processes.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled))
    func `inspects grouped HTTP services across stop and restart`() async throws {
        #if os(Linux) || os(macOS)
        try #require(WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal && WendyE2EMachine.current.os == .linux)
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withProject(
                cli: cli, imageMayBeImported: false, mode: .prebuiltCompose
            ) { app in
                let sibling = try await HTTPAppFixture.allocateManagedPort(cli, excluding: app.port)
                let work = try #require(cli.workingDirectory)
                let compose = URL(fileURLWithPath: work).appendingPathComponent(app.app + "/compose.yml")
                try ComposeWatch.requireAvailablePorts([app.port, sibling])
                let pair = try ComposeWatch.pair(Data(contentsOf: compose), webPort: app.port, siblingPort: sibling, edited: false)
                try pair.write(to: compose, options: .atomic)
                let siblingURL = "http://\(app.httpHost):\(sibling)/ready"
                try await app.deploy(cli)
                let first = try await runningInstances(cli, app, siblingURL)
                let firstPIDs = try await snapshot(cli, app, state: "running", phase: "initial")

                try await app.stop(cli, expectedVersion: nil)
                try DashboardRuntime.requireRefused(sibling)
                _ = try await snapshot(cli, app, state: "stopped", phase: "stopped")

                try await app.start(cli)
                let next = try await runningInstances(cli, app, siblingURL)
                let nextPIDs = try await snapshot(cli, app, state: "running", phase: "restarted")
                #expect(first.isDisjoint(with: next))
                #expect(firstPIDs.isDisjoint(with: nextPIDs))
            }
        }
        #else
        throw AppTerminalError("Local managed Linux fixture required")
        #endif
    }

    /**
     In a terminal, top refreshes host metrics and groups both HTTP services under
     their app. Selecting that app shows its listeners and live request logs.
     Stop from a service row closes both endpoints. Start brings both back from
     new processes while the peer keeps serving. Quit restores the terminal.
     */
    @Test(
        .enabled(
            if: managedHTTPAppTestsEnabled
                && (ProcessInfo.processInfo.environment["WENDY_E2E_INTERACTIVE_TOP"] == "true"
                    || ProcessInfo.processInfo.environment["WENDY_E2E_DASHBOARD_PYTHON"] != nil)
        )
    )
    func `diagnoses and restarts a service group in interactive top`() async throws {
        #if os(Linux) || os(macOS)
        try #require(!WendyE2EEnvironment.parallel && WendyE2EMachine.current.os == .linux)
        try #require(WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal)
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false, mode: .prebuiltCompose) { app in
                let sibling = try await HTTPAppFixture.allocateManagedPort(cli, excluding: app.port)
                let work = try #require(cli.workingDirectory)
                let compose = URL(fileURLWithPath: work).appendingPathComponent(app.app + "/compose.yml")
                try ComposeWatch.requireAvailablePorts([app.port, sibling])
                let pair = try ComposeWatch.pair(Data(contentsOf: compose), webPort: app.port, siblingPort: sibling, edited: false)
                try pair.write(to: compose, options: .atomic)
                try await app.deploy(cli)
                let web = try await DashboardRuntime.request(app, using: cli, retry: true)
                let other = try await DashboardRuntime.request(app, using: cli, port: sibling, version: "sibling-v1", retry: true)
                try #require(web.instance != other.instance)
                try await app.requireState(cli, "RUNNING", expectedVersion: nil)
                try await HTTPAppFixture.withComposeApp(cli: cli) { peer in
                    let witness = try await DashboardRuntime.request(peer, using: cli, retry: true)
                    let runtime = DashboardRuntime(cli: cli, app: app, peer: peer, instance: web.instance, peerInstance: witness.instance)
                    try await runtime.interactiveTop(sibling: sibling)
                }
            }
        }
        #else
        throw AppTerminalError("Local managed Linux fixture required")
        #endif
    }

    private func runningInstances(
        _ cli: WendyE2ESession, _ app: HTTPAppFixture, _ siblingURL: String
    ) async throws -> Set<UUID> {
        let web = try await app.response(cli)
        let sibling = try await app.response(cli, endpoint: siblingURL, expectedVersion: "sibling-v1")
        let ids = try [web, sibling].map { try #require(UUID(uuidString: $0.instance)) }
        try #require(Set(ids).count == 2)
        try await app.requireState(cli, "RUNNING", expectedVersion: nil)
        return Set(ids)
    }

    private func snapshot(
        _ cli: WendyE2ESession, _ app: HTTPAppFixture, state: String, phase: String
    ) async throws -> Set<Int> {
        let directory = URL(fileURLWithPath: try #require(cli.recorder?.testDirectoryPath))
        let before = try await DeviceTopSnapshot.sample(cli, app: app.app, state: state)
        func save(_ facts: DeviceTopSnapshot.Facts, _ sample: String) throws {
            let path = directory.appendingPathComponent("top-" + phase + "-" + sample + ".json")
            try JSONEncoder().encode(facts).write(to: path, options: .withoutOverwriting)
        }
        try save(before, "before")
        func top(json: Bool) async throws -> String {
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["WENDY_RUN_NO_CLOUD_FALLBACK=1", "wendy", json ? "--json" : "--json=false",
                            "--device", app.device, "device", "top"],
                timeoutSeconds: 15, requireUTF8: true
            )
            try result.requireSuccess()
            try #require(result.stderr == (json ? "" : "Hint: connected without mTLS. Run 'wendy device setup' to provision this device.\n"))
            return result.stdout
        }
        let json = try await top(json: true)
        let plain = try await top(json: false)
        let after = try await DeviceTopSnapshot.sample(cli, app: app.app, state: state)
        try save(after, "after")
        try DeviceTopSnapshot.verify(app: app.app, state: state, before: before, after: after, json: json, plain: plain)
        return Set(after.services.values.map(\.pid))
    }
}
