#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    struct InteractiveTopControls {
        private let app = "e2e-00000000-0000-4000-8000-000000000001"
        private let peer = "e2e-11111111-0000-4000-8000-000000000002"

        private func render(
            _ names: [String],
            selected: Set<String>,
            status: String,
            running: Bool = true
        ) throws -> WendyE2ETerminalScreen {
            var lines = [
                running ? "Apps: 2  ● 2 running  ○ 0 stopped" : "Apps: 2  ● 1 running  ○ 1 stopped",
                status, "APP   CPU%  MEM  STATE  │ OPEN PORTS",
            ]
            for name in names {
                let live = name == peer || running
                let row =
                    live ? "● " + name + "  0.0 12.1 MB running" : "○ " + name + "  - — stopped"
                lines.append(
                    (selected.contains(name) ? "\u{1b}[48;2;159;226;191m" + row + "\u{1b}[0m" : row)
                        + " │"
                )
            }
            var screen = try WendyE2ETerminalScreen(rows: 16, columns: 150)
            _ = try screen.feed(Array(lines.joined(separator: "\r\n").utf8))
            return screen
        }

        @Test func bindsStopToTheCompleteServiceFrame() throws {
            let group = app + " [group]"
            let rows = [group, "↳ sibling", "↳ web", peer]
            let stopped = "Stopping " + app + "…"
            func ack(_ names: [String], selected: Set<String>, status: String) throws -> Bool {
                try DeviceTopTable.acknowledgesStop(
                    render(names, selected: selected, status: status),
                    app: app,
                    peer: peer
                )
            }
            #expect(try ack(rows, selected: ["↳ web"], status: stopped))
            for selection: Set<String> in [[], [group], ["↳ web", peer]] {
                #expect(try !ack(rows, selected: selection, status: stopped))
            }
            for order in [
                Array(rows.dropLast()), rows + ["other"], rows + [peer],
                [group, "↳ sibling", peer, "↳ web"],
            ] {
                #expect(try !ack(order, selected: ["↳ web"], status: stopped))
            }
            #expect(try !ack(rows, selected: ["↳ web"], status: "Stopping " + peer + "…"))
            let off = try render(rows, selected: [group], status: "", running: false)
            #expect(
                try DeviceTopTable(off, app: app, peer: peer, running: false)?.selected == group
            )
            #expect(try DeviceTopTable(off, app: app, peer: peer, running: true) == nil)
        }

        @Test func replacesBothServicesAndPreservesTheServingPeer() {
            let before = ["web": 10104, "sibling": 10059, "peer": 10253]
            let after = ["web": 10643, "sibling": 10598, "peer": 10253]
            func processes(_ final: [String: Int]) -> Bool {
                DashboardRuntime.replacedGroupProcesses(before: before, after: final, peer: "peer")
            }
            #expect(processes(after))
            for change in [
                ["web": 10059], ["sibling": 10643], ["peer": 10599], ["other": 101],
            ] {
                #expect(!processes(after.merging(change) { _, value in value }))
            }
            #expect(!processes(after.filter { $0.key != "sibling" }))

            func reply(_ instance: String, _ requests: Int) -> HTTPAppFixture.Response {
                .init(
                    app: peer,
                    instance: instance,
                    version: "1.0.0",
                    requests: requests,
                    burstBytesPerStream: 0
                )
            }
            func instances(_ web: String, _ sibling: String, _ peerID: String, _ count: Int) -> Bool
            {
                DashboardRuntime.replacedGroupInstances(
                    previous: ["web1", "sibling1", "peer1"],
                    web: web,
                    sibling: sibling,
                    peerBefore: reply("peer1", 4),
                    peerAfter: reply(peerID, count)
                )
            }
            #expect(instances("web2", "sibling2", "peer1", 7))
            #expect(!instances("sibling1", "sibling2", "peer1", 7))
            #expect(!instances("web2", "web2", "peer1", 7))
            #expect(!instances("web2", "sibling2", "peer2", 7))
            #expect(!instances("web2", "sibling2", "peer1", 4))
        }

        @Test func bindsHostMetersListenerPanelAndFreshServiceLog() {
            let memory = "Mem[|||3.1 GB/12 GB]"
            #expect(DeviceTopTable.hasMeters(["CPU(4)[—]", memory], sampled: false))
            #expect(DeviceTopTable.hasMeters(["CPU(4)[||43.2%]", memory], sampled: true))
            #expect(!DeviceTopTable.hasMeters(["CPU(4)[—]", memory], sampled: true))
            #expect(!DeviceTopTable.hasMeters(["CPU(4)[102.0%]", memory], sampled: true))
            #expect(!DeviceTopTable.hasMeters(["CPU(4)[45.0%]", "Mem[0 B/0 B]"], sampled: true))
            let panel = [
                " │" + String((" OPEN PORTS — " + app).prefix(34)), "  │ tcp 0.0.0.0:18181",
                " │tcp 0.0.0.0:18555",
            ]
            #expect(DeviceTopTable.showsPorts(panel, app: app, ports: [18555, 18181]))
            #expect(
                !DeviceTopTable.showsPorts(panel + [panel[1]], app: app, ports: [18555, 18181])
            )
            #expect(!DeviceTopTable.showsPorts(panel, app: peer, ports: [18555, 18181]))
            let line =
                "18:34:27 INFO [\(app)_web] INFO app=\(app) instance=abc version=1.0.0 request=17"
            func visible(_ text: String) -> Bool {
                DeviceTopTable.showsRequest(
                    [text],
                    app: app,
                    role: "web",
                    instance: "abc",
                    version: "1.0.0",
                    requests: 17
                )
            }
            #expect(visible(line))
            for bad in [
                line + "0", line.replacingOccurrences(of: "_web]", with: "_sibling]"),
                line.replacingOccurrences(of: "instance=abc", with: "instance=other"),
                "18:34:27 WARN [foreign] echoed " + line,
            ] { #expect(!visible(bad)) }
        }
    }
#endif
