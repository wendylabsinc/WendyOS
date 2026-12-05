#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    extension DashboardRuntime {
        func interactiveTop(sibling: Int) async throws {
            let group = app.app + " [group]"
            let peerTask = peer.app + "_web"
            let tasks: Set<String> = [app.app + "_web", app.app + "_sibling", peerTask]
            let initialWeb = try await Self.request(app, using: cli, retry: true)
            let initialSibling = try await Self.request(
                app,
                using: cli,
                port: sibling,
                version: "sibling-v1",
                retry: true
            )
            let initialPeer = try await Self.request(peer, using: cli, retry: true)
            let ids = Set([initialWeb.instance, initialSibling.instance, initialPeer.instance])
            try #require(
                initialWeb.instance == instance && initialPeer.instance == peerInstance
                    && ids.count == 3 && Set([app.port, sibling, peer.port]).count == 3
                    && app.app != peer.app
            )
            @Sendable func exactTasks(_ names: Set<String>) async throws -> [String: Int] {
                let actual = try await self.tasks(names).pids
                guard Set(actual.keys) == names else {
                    throw DashboardFailure("Unexpected interactive top task inventory")
                }
                return actual
            }
            let before = try await exactTasks(tasks)
            let work = try #require(cli.workingDirectory)
            let config = URL(fileURLWithPath: work).appendingPathComponent(
                "top-" + UUID().uuidString
            )
            let files = FileManager.default
            try files.createDirectory(
                at: config,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer {
                do { try files.removeItem(at: config) } catch {
                    Issue.record(error, "Could not remove private top config")
                }
            }
            try Data(#"{"completionPromptDismissed":true}"#.utf8).write(
                to: config.appendingPathComponent("config.json")
            )
            try await terminal(
                ["device", "top", "--interval", "3s"],
                config: config,
                transcript: "device-top.pty",
                colored: true,
                forbidden: ["app=" + peer.app, "[" + peerTask + "]", initialPeer.instance],
                check: { lines in
                    for line in lines {
                        let text = line.trimmingCharacters(in: .whitespaces)
                        if text.contains("DEVICE OFFLINE")
                            || [
                                "Error stopping ", "Error starting ", "Logs unavailable:",
                                "Log stream ended",
                            ].contains(where: { text.hasPrefix($0) })
                        {
                            throw DashboardFailure("Interactive top reported: " + text)
                        }
                    }
                }
            ) { term in
                try await term.waitFor("first host meter sample") {
                    DeviceTopTable.hasMeters($0, sampled: false)
                }
                try await term.waitFor("refreshed host meter sample") {
                    DeviceTopTable.hasMeters($0, sampled: true)
                }
                func select(_ wanted: String, running: Bool) async throws {
                    func table(_ selected: String?) async throws -> DeviceTopTable {
                        try await term.untilScreen("complete top table with expected highlight") {
                            screen in
                            guard
                                let frame = try DeviceTopTable(
                                    screen,
                                    app: app.app,
                                    peer: peer.app,
                                    running: running
                                ),
                                selected == nil || selected == frame.selected
                            else { return nil }
                            return frame
                        }
                    }
                    var frame = try await table(nil)
                    for _ in frame.rows.indices {
                        if frame.selected == wanted { return }
                        let from = try #require(frame.rows.firstIndex(of: frame.selected))
                        let to = try #require(frame.rows.firstIndex(of: wanted))
                        let step = to > from ? 1 : -1
                        let neighbor = frame.rows[from + step]
                        try await term.send(step == 1 ? "j" : "k")
                        frame = try await table(neighbor)
                    }
                    throw DashboardFailure("Could not select " + wanted)
                }
                try await select(peer.app, running: true)
                try await term.waitFor("peer listener") {
                    DeviceTopTable.showsPorts($0, app: peer.app, ports: [peer.port])
                }
                try await select(group, running: true)
                try await term.waitFor("two group listeners") {
                    DeviceTopTable.showsPorts($0, app: app.app, ports: [app.port, sibling])
                }
                try await term.send("\r")
                try await term.waitFor("selected group log stream") {
                    $0.prefix(2).map { $0.trimmingCharacters(in: .whitespaces) } == [
                        "Logs: " + app.app, "Following logs",
                    ]
                }
                let challenge = try await Self.request(peer, using: cli, retry: true)
                try #require(
                    challenge.instance == initialPeer.instance
                        && challenge.requests > initialPeer.requests
                )
                for (role, port, first) in [
                    ("web", app.port, initialWeb), ("sibling", sibling, initialSibling),
                ] {
                    let fresh = try await Self.request(
                        app,
                        using: cli,
                        port: port,
                        version: first.version,
                        retry: true
                    )
                    try #require(
                        fresh.instance == first.instance && fresh.requests > first.requests
                    )
                    try await term.waitFor("fresh \(role) request in selected group logs") {
                        lines in
                        DeviceTopTable.showsRequest(
                            lines,
                            app: app.app,
                            role: role,
                            instance: fresh.instance,
                            version: fresh.version,
                            requests: fresh.requests
                        )
                    }
                }
                try await term.send("\u{1b}")
                try await select("↳ web", running: true)
                try await term.send("x")
                let _: Bool = try await term.untilScreen(
                    "stop acknowledged on the selected service"
                ) { screen in
                    try DeviceTopTable.acknowledgesStop(screen, app: app.app, peer: peer.app)
                        ? true : nil
                }
                let _: DeviceTopTable = try await term.untilScreen(
                    "stopped group and running peer",
                    seconds: 25
                ) {
                    try DeviceTopTable($0, app: app.app, peer: peer.app, running: false)
                }
                try Self.requireRefused(app.port)
                try Self.requireRefused(sibling)
                let retained = try await Self.request(peer, using: cli, retry: true)
                try #require(
                    retained.instance == initialPeer.instance
                        && retained.requests > challenge.requests
                )
                let stopped = try await exactTasks([peerTask])
                try #require(stopped[peerTask] == before[peerTask])
                try await select(group, running: false)
                try await term.waitFor("stopped app port panel") { lines in
                    DashboardView.panes(lines).contains {
                        $0.1.trimmingCharacters(in: .whitespaces) == "(app is stopped)"
                    }
                }
                try await term.send("s")
                let _: DeviceTopTable = try await term.untilScreen(
                    "running group after start",
                    seconds: 20
                ) {
                    try DeviceTopTable($0, app: app.app, peer: peer.app, running: true)
                }
            }
            let after = try await exactTasks(tasks)
            try #require(Self.replacedGroupProcesses(before: before, after: after, peer: peerTask))
            let web = try await Self.request(app, using: cli, retry: true)
            let siblingResponse = try await Self.request(
                app,
                using: cli,
                port: sibling,
                version: "sibling-v1",
                retry: true
            )
            let peerAfter = try await Self.request(peer, using: cli, retry: true)
            try #require(
                Self.replacedGroupInstances(
                    previous: ids,
                    web: web.instance,
                    sibling: siblingResponse.instance,
                    peerBefore: initialPeer,
                    peerAfter: peerAfter
                )
            )
        }

        static func replacedGroupProcesses(
            before: [String: Int],
            after: [String: Int],
            peer: String
        ) -> Bool {
            let fresh = Set(after.filter { $0.key != peer }.values)
            return before.keys == after.keys && before[peer] != nil && after[peer] == before[peer]
                && fresh.count == 2 && fresh.isDisjoint(with: before.values)
        }

        static func replacedGroupInstances(
            previous: Set<String>,
            web: String,
            sibling: String,
            peerBefore: HTTPAppFixture.Response,
            peerAfter: HTTPAppFixture.Response
        ) -> Bool {
            let fresh = Set([web, sibling])
            return fresh.count == 2 && fresh.isDisjoint(with: previous)
                && peerAfter.instance == peerBefore.instance
                && peerAfter.requests > peerBefore.requests
        }
    }
#endif
