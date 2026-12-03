#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    extension DashboardRuntime {
        func exercise() async throws {
            try #require(app.app != peer.app && app.port != peer.port && instance != peerInstance)
            let before = try await tasks(names)
            let unaffected = before.removing(app.app)
            let config = URL(fileURLWithPath: try #require(cli.workingDirectory))
                .appendingPathComponent("dashboard-" + UUID().uuidString)
            try FileManager.default.createDirectory(
                at: config,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer {
                do { try FileManager.default.removeItem(at: config) } catch {
                    Issue.record(error, "Could not remove private dashboard config")
                }
            }
            try Data(#"{"completionPromptDismissed":true}"#.utf8).write(
                to: config.appendingPathComponent("config.json")
            )
            try await terminal(
                ["device", "dashboard", "--app", app.app],
                config: config,
                transcript: "dashboard.pty",
                forbidden: ["app=" + peer.app, "[" + peer.app + "_web]", peerInstance],
                check: { try DashboardView.checkPeer($0, name: peer.app, instance: peerInstance) },
                body: dashboard
            )
            let afterQuit = try await tasks(names)
            try #require(afterQuit == before)
            try await requireInstance(app, instance)
            try await requireInstance(peer, peerInstance)

            try await terminal(
                ["device", "apps", "list"],
                config: config,
                transcript: "app-list.pty",
                check: DashboardView.checkList
            ) { term in
                try await operate(term, running: true, key: "x")
                try await term.waitFor("stopped target and running peer", seconds: 25) {
                    validRows($0, running: false) != nil
                }
                try Self.requireRefused(app.port)
                let stopped = try await tasks([peer.app + "_web"])
                try #require(stopped == unaffected)
                try await requireInstance(peer, peerInstance)
                try await operate(term, running: false, key: "s")
                try await term.waitFor("both apps running after start") {
                    validRows($0, running: true) != nil
                }
            }
            let after = try await tasks(names)
            try #require(
                after.removing(app.app) == unaffected && after.pids[app.app] != before.pids[app.app]
            )
            let new = try await Self.request(app, using: cli, retry: true)
            try #require(new.instance != instance)
            try await requireInstance(peer, peerInstance)
        }

        private func requireInstance(_ target: HTTPAppFixture, _ expected: String) async throws {
            let reply = try await Self.request(target, using: cli)
            try #require(reply.instance == expected)
        }

        private func dashboard(_ term: DashboardTerminal) async throws {
            try await term.waitFor("selected running app and dashboard navigation") { lines in
                DashboardView.panes(lines).contains {
                    $0.0.contains(app.app) && $0.0.contains("RUNNING")
                }
                    && lines.contains { $0.contains("G/g end/start") }
            }
            try await term.waitFor(
                "selected CPU and memory samples",
                seconds: 35,
                DashboardView.metrics
            )
            try await requireInstance(peer, peerInstance)
            let chosen = try await Self.request(app, using: cli)
            try #require(chosen.instance == instance)
            let marker =
                "app=\(app.app) instance=\(instance) version=1.0.0 request=\(chosen.requests)"
            try await term.waitFor("fresh selected request") { lines in
                DashboardView.panes(lines).contains { _, right in
                    guard right.contains("[\(app.app)]"), let match = right.range(of: marker) else {
                        return false
                    }
                    return right[match.upperBound...].first?.isNumber != true
                }
            }
            var last = chosen
            for _ in 0..<14 {
                last = try await Self.request(app, using: cli)
                try #require(last.instance == instance)
            }
            let penultimate = last.requests - 1
            let end = try await term.until("tail of new requests") { lines -> Int? in
                let requests = DashboardView.requests(lines)
                return requests.contains(penultimate) ? requests.max() : nil
            }
            try await term.send("g")
            let start = try await term.until("start of log history") { lines -> [Int]? in
                let values = DashboardView.requests(lines)
                return values.max().map { $0 < end } == true ? values : nil
            }
            try await term.send("\u{1b}[B")
            try await term.waitFor("scroll down") { lines in
                let rows = DashboardView.requests(lines)
                return !rows.isEmpty && rows != start
            }
            try await term.send("\u{1b}[A")
            try await term.waitFor("scroll back") { DashboardView.requests($0) == start }
            try await term.send("G")
            try await term.waitFor("return to live tail") {
                (DashboardView.requests($0).max() ?? 0) >= end
            }
            let divider = try await term.until("original log pane") { lines in
                DashboardView.panes(lines).first { $0.1.contains("LOGS") }?.0.count
            }
            try await term.resize(rows: 25, columns: 330)
            try await term.waitFor("resized log pane and complete metrics") { lines in
                DashboardView.panes(lines).contains {
                    $0.0.count < divider && $0.1.contains("LOGS")
                } && DashboardView.metrics(lines)
            }
        }

        private func validRows(_ lines: [String], running: Bool) -> [DashboardView.Row]? {
            let rows = DashboardView.rows(lines, target: app.app, peer: peer.app)
            return rows.count == 2
                && rows.allSatisfy { $0.running == ($0.name == peer.app || running) } ? rows : nil
        }

        func operate(_ term: DashboardTerminal, running: Bool, key: String) async throws {
            let rows = try await term.until("owned app rows") { validRows($0, running: running) }
            let index = try #require(rows.firstIndex { $0.name == app.app })
            if !rows[index].selected { try await term.send(index == 0 ? "\u{1b}[A" : "\u{1b}[B") }
            let selected: @Sendable ([String]) -> Bool = { lines in
                validRows(lines, running: running)?.contains { $0.name == app.app && $0.selected }
                    == true
            }
            try await term.waitFor("highlighted target", selected)
            try await term.send("r")
            let promptRow = try await term.until("full selected ID in confirmation") {
                lines -> Int? in
                guard selected(lines), DashboardView.removalPrompts(lines) == [app.app] else {
                    return nil
                }
                return lines.firstIndex {
                    $0.trimmingCharacters(in: .whitespaces) == "Remove \(app.app)? [y/N]"
                }
            }
            try await term.send("n")
            try await term.waitFor("confirmation row cleared") { lines in
                selected(lines) && lines[promptRow].trimmingCharacters(in: .whitespaces).isEmpty
            }
            // While confirming, the table ignores navigation. Observe a real round trip
            // before sending a state-changing key, even if a redraw briefly erased the prompt.
            try await term.send(index == 0 ? "\u{1b}[B" : "\u{1b}[A")
            try await term.waitFor("peer selected after cancel") { lines in
                validRows(lines, running: running)?.contains { $0.name == peer.app && $0.selected }
                    == true
            }
            try await term.send(index == 0 ? "\u{1b}[A" : "\u{1b}[B")
            try await term.waitFor("target reselected after cancel", selected)
            try await term.send(key)
        }
    }
#endif
