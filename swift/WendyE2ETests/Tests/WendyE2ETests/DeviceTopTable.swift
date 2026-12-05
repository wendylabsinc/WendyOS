#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    /// One complete top table, including the cell style of the selected row's state symbol.
    struct DeviceTopTable: Equatable {
        let rows: [String]
        let selected: String

        init?(_ screen: WendyE2ETerminalScreen, app: String, peer: String, running: Bool) throws {
            let group = app + " [group]"
            let labels = Set([group, "↳ web", "↳ sibling", peer])
            let summary =
                running ? "Apps: 2  ● 2 running  ○ 0 stopped" : "Apps: 2  ● 1 running  ○ 1 stopped"
            let lines = screen.display
            guard lines.contains(where: { $0.trimmingCharacters(in: .whitespaces) == summary })
            else { return nil }
            var rows: [String] = []
            var selected: String?
            for (y, line) in lines.enumerated() {
                guard let divider = line.firstIndex(of: "│") else { continue }
                let left = line[..<divider]
                let fields = left.split(whereSeparator: \.isWhitespace)
                guard let symbol = fields.first, symbol != "APP" else { continue }
                guard fields.count >= 4, symbol == "●" || symbol == "○" else { return nil }
                let end = fields[1] == "↳" || fields[2] == "[group]" ? 3 : 2
                let name = fields[1..<end].joined(separator: " ")
                let live = name == peer || running
                guard labels.contains(name), !rows.contains(name), symbol == (live ? "●" : "○"),
                    fields.last == (live ? "running" : "stopped")
                else { return nil }
                let values = fields[end..<(fields.count - 1)]
                if live {
                    guard
                        let match = values.joined(separator: " ").wholeMatch(
                            of: #/([0-9]+\.[0-9]) ([0-9]+(?:\.[0-9])?) (?:[kMG]B|B)/#
                        ),
                        let cpu = Double(match.1), cpu <= 100, let memory = Double(match.2),
                        name == peer || memory > 0
                    else { return nil }
                } else if Array(values) != ["-", "—"] {
                    return nil
                }
                rows.append(name)
                // Only whitespace precedes the symbol, so the character offset equals its cell column.
                let column = left.distance(from: left.startIndex, to: symbol.startIndex)
                if try screen.hasExplicitBackground(row: y, column: column) {
                    guard selected == nil else { return nil }
                    selected = name
                }
            }
            guard Set(rows) == labels, let i = rows.firstIndex(of: group), i + 2 < rows.count,
                Set(rows[(i + 1)...(i + 2)]) == ["↳ web", "↳ sibling"], let selected
            else { return nil }
            self.rows = rows
            self.selected = selected
        }

        static func hasMeters(_ lines: [String], sampled: Bool) -> Bool {
            let trimmed = lines.map { $0.trimmingCharacters(in: .whitespaces) }
            guard let cpu = trimmed.first(where: { $0.hasPrefix("CPU(") }),
                let match = cpu.wholeMatch(of: #/CPU\([1-9][0-9]*\)\[[| ]*(—|[0-9]+\.[0-9]%)\]/#),
                (match.1 != "—") == sampled
            else { return false }
            if sampled {
                guard let percent = Double(match.1.dropLast()), (0...100).contains(percent) else {
                    return false
                }
            }
            return trimmed.contains {
                $0.wholeMatch(
                    of:
                        #/Mem\[[| ]*[1-9][0-9]*(?:\.[0-9])? (?:[kMG]B|B)\/[1-9][0-9]*(?:\.[0-9])? (?:[kMG]B|B)\]/#
                ) != nil
            }
        }

        static func showsPorts(_ lines: [String], app: String, ports: [Int]) -> Bool {
            let panel = lines.compactMap { line -> String? in
                guard let divider = line.firstIndex(of: "│") else { return nil }
                return line[line.index(after: divider)...].trimmingCharacters(in: .whitespaces)
            }
            let title = (" OPEN PORTS — " + app).prefix(34).trimmingCharacters(in: .whitespaces)
            guard panel.first == title else { return false }
            let entries = panel.dropFirst().filter { !$0.isEmpty }.map {
                $0.split(whereSeparator: \.isWhitespace).joined(separator: " ")
            }
            return entries.sorted() == ports.map { "tcp 0.0.0.0:\($0)" }.sorted()
        }

        static func acknowledgesStop(
            _ screen: WendyE2ETerminalScreen,
            app: String,
            peer: String
        ) throws -> Bool {
            guard
                try DeviceTopTable(screen, app: app, peer: peer, running: true)?.selected == "↳ web"
            else { return false }
            return screen.display.contains { row in
                let status = row.trimmingCharacters(in: .whitespaces)
                return status == "Stopping " + app + "…" || status == "Stopped " + app
            }
        }

        static func showsRequest(
            _ lines: [String],
            app: String,
            role: String,
            instance: String,
            version: String,
            requests: Int
        ) -> Bool {
            let marker = "app=\(app) instance=\(instance) version=\(version) request=\(requests)"
            let prefix =
                #"^\s*\d{2}:\d{2}:\d{2}\s+(?:[A-Z]+\s+)?"#
                + NSRegularExpression.escapedPattern(for: "[\(app)_\(role)]") + #"\s+"#
            return lines.contains { line in
                guard line.range(of: prefix, options: .regularExpression) != nil,
                    let match = line.range(of: marker)
                else { return false }
                return line[match.upperBound...].first?.isWhitespace ?? true
            }
        }
    }
#endif
