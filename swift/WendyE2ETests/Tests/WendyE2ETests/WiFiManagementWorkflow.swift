#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    extension PrivateWiFiFixture {
        func manageTable(saved: Bool) async throws {
            let secret = try passphrase()
            let folder = URL(fileURLWithPath: try #require(cli.workingDirectory))
                .appendingPathComponent("wifi-" + UUID().uuidString)
            try FileManager.default.createDirectory(
                at: folder,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer {
                do { try FileManager.default.removeItem(at: folder) } catch {
                    Issue.record(error, "Wi-Fi config cleanup failed")
                }
            }
            try Data(#"{"completionPromptDismissed":true}"#.utf8).write(
                to: folder.appendingPathComponent("config.json")
            )
            var args = [
                "-u", "CI", "-u", "NO_COLOR", "TERM=xterm-256color", "COLORTERM=truecolor",
                "COLORFGBG=15;0", "WENDY_CONFIG_DIR=" + folder.path,
                "WENDY_RUN_NO_CLOUD_FALLBACK=1", "WENDY_ANALYTICS=false", "WENDY_NO_UPDATE_CHECK=1",
            ]
            if saved { args.append("NO_COLOR=1") }
            args += [
                "wendy", "--device", "127.0.0.1:50051", "device", "wifi",
                "--allow-unverified-device",
            ]
            try await WiFiTableTerminal.run(
                in: cli,
                executable: "/usr/bin/env",
                arguments: args,
                passphrase: secret
            ) { term in
                let both: Set<String> = [secured, open]
                @Sendable func parsed(_ lines: [String]) -> WiFiManagementTable? {
                    WiFiManagementTable(lines, secured: secured, peer: open)
                }
                func choose(_ ssid: String) async throws {
                    try await term.send("/")
                    try await term.waitFor("filter editor") {
                        $0.contains { $0.contains("Filter:") }
                    }
                    try await term.send(ssid)
                    try await term.waitFor("one matching Wi-Fi row") { lines in
                        lines.contains {
                            $0.contains("Filter:") && $0.contains(ssid) && $0.contains("1/2")
                        } && parsed(lines)?.rows.map(\.ssid) == [ssid]
                    }
                    try await term.send("\r")
                }
                try await term.waitFor("two unknown networks", seconds: 18) { lines in
                    lines.contains { $0.contains("WiFi networks") }
                        && parsed(lines)?.matches(both, known: [], connected: []) == true
                }
                try await choose(secured)
                try await term.waitFor("secured password prompt") { lines in
                    lines.contains { $0.contains("Password for " + secured) }
                }
                try await WiFiTableTerminal.enterPassphrase(secret, into: term)
                try await term.waitFor("masked input") { $0.contains { $0.contains("••••") } }
                try await term.send("\r")
                try await term.waitFor("secured connected", seconds: 20) {
                    parsed($0)?.matches(both, known: [secured], connected: [secured]) == true
                }
                try await observe("secured")
                try await choose(open)
                try await term.waitFor("open peer replaced secured association", seconds: 20) {
                    parsed($0)?.matches(both, known: both, connected: [open]) == true
                }
                try await observe("open")
                if saved { try await manageSaved(term) }
            }
        }

        private func manageSaved(_ term: DashboardTerminal) async throws {
            @Sendable func snapshot(
                _ lines: [String],
                ranking: Bool = false,
                message: String? = nil,
                allowCleared: Bool = false
            ) -> WiFiManagementTable? {
                guard
                    let table = WiFiManagementTable(
                        lines,
                        secured: secured,
                        peer: open,
                        ranking: ranking,
                        message: message,
                        allowCleared: allowCleared
                    ),
                    table.matches([secured, open], known: [secured, open], connected: [open])
                else { return nil }
                return table
            }
            func selectSecured(_ previous: String?) async throws {
                @Sendable func direction(_ lines: [String]) -> String? {
                    guard let table = snapshot(lines, message: previous, allowCleared: true),
                        table.rows.filter(\.selected).count == 1,
                        let selected = table.rows.first(where: \.selected)
                    else { return nil }
                    if selected.ssid == secured { return "selected" }
                    return table.rows.first?.ssid == open ? "j" : "k"
                }
                let key = try await term.until("saved networks and cursor", direction)
                if key != "selected" {
                    try await term.send(key)
                    try await term.waitFor("inactive secured row selected") {
                        direction($0) == "selected"
                    }
                }
            }
            func preview(_ previous: String?) async throws {
                try await selectSecured(previous)
                try await term.send("r")
                try await term.waitFor("peer first in rank mode") {
                    snapshot($0, ranking: true)?.rows.map(\.ssid) == [open, secured]
                }
                try await term.send("k")
                try await term.waitFor("secured proposed first") { lines in
                    let table = snapshot(lines, ranking: true)
                    return table?.rows.map(\.ssid) == [secured, open]
                        && table?.rows.first?.selected == true
                }
            }
            try await observe("rank-baseline")
            try await preview(nil)
            try await term.send("\u{1B}")
            let canceled = "Cancelled rank edit."
            try await term.waitFor("canceled order restored") {
                snapshot($0, message: canceled)?.rows.map(\.ssid) == [open, secured]
            }
            try await observe("rank-canceled")
            try await preview(canceled)
            try await term.send("j")
            try await term.waitFor("open proposed first") { lines in
                let table = snapshot(lines, ranking: true)
                return table?.rows.map(\.ssid) == [open, secured]
                    && table?.rows.last?.selected == true
            }
            try await term.send("\r")
            let committed = "Updated priority for 2 known networks."
            try await term.waitFor("committed saved order") {
                snapshot($0, message: committed)?.rows.map(\.ssid) == [open, secured]
            }
            try await observe("rank-committed")
            try await selectSecured(committed)
            try await term.send("f")
            try await term.waitFor("only inactive network forgotten") { lines in
                WiFiManagementTable(
                    lines,
                    secured: secured,
                    peer: open,
                    message: "Forgot " + secured + "."
                )?.matches([secured, open], known: [open], connected: [open]) == true
            }
            try await observe("rank-forgotten")
            try await observe("open")
        }
    }
#endif
