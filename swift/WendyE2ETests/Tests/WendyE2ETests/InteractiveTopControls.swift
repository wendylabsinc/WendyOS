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
