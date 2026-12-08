import Foundation
import Testing

/// Predicates on the currently displayed terminal cells. Partial redraws cannot authorize an action.
enum DashboardView {
    struct Row: Equatable {
        let name: String
        let selected: Bool
        let running: Bool
    }

    static func panes(_ lines: [String]) -> [(String, String)] {
        lines.compactMap { line in
            guard let divider = line.firstIndex(of: "│") else { return nil }
            return (String(line[..<divider]), String(line[line.index(after: divider)...]))
        }
    }

    static func metrics(_ lines: [String]) -> Bool {
        let labels = panes(lines).map { $0.0.trimmingCharacters(in: .whitespaces) }
        var seen = Set<String>()
        for (label, next) in zip(labels, labels.dropFirst()) {
            guard
                let metric = label.wholeMatch(
                    of: #/[0-9]{2}:[0-9]{2}:[0-9]{2} container\.(cpu|memory)\.usage/#
                )
            else { continue }
            let pair = next.split(whereSeparator: \.isWhitespace)
            let cpu = metric.1 == "cpu"
            guard seen.insert(String(metric.1)).inserted, pair.count == 2,
                let number = Double(pair[0]), number.isFinite, number >= 0,
                cpu ? pair[1] == "s" : number > 0 && pair[1] == "By"
            else { return false }
        }
        return seen.count == 2
    }

    static func requests(_ lines: [String]) -> [Int] {
        panes(lines).flatMap { pane in
            pane.1.matches(of: #/request=([0-9]+)/#).compactMap { Int($0.1) }
        }
    }

    static func checkPeer(_ lines: [String], name: String, instance: String) throws {
        for (_, right) in panes(lines) where right.contains(name) || right.contains(instance) {
            throw DashboardFailure("Peer log in selected dashboard")
        }
    }

    static func checkList(_ lines: [String]) throws {
        if lines.contains(where: {
            $0.prefixMatch(of: #/^\s*(?:Error:|Poll (?:error|notice):)/#) != nil
        }) {
            throw DashboardFailure("App list reported a diagnostic")
        }
    }

    static func removalPrompts(_ lines: [String]) -> [String] {
        lines.flatMap { line in
            line.matches(of: #/Remove (\S+)\? \[y/N\]/#).map { String($0.1) }
        }
    }

    static func rows(_ lines: [String], target: String, peer: String) -> [Row] {
        var rows: [Row] = []
        var summaries: [[Int]] = []
        for line in lines {
            if let counts = line.prefixMatch(
                of: #/^\s*2 apps\s+● ([0-2]) running\s+○ ([0-2]) stopped\b/#
            ) {
                summaries.append([Int(counts.1)!, Int(counts.2)!])
            }
            guard let row = line.prefixMatch(of: #/^\s*(>?)\s*([●○↻])\s+(\S+)/#), row.3 != "↳"
            else { continue }
            guard row.range.upperBound < line.endIndex, row.2 != "↻",
                let id = row.3.wholeMatch(of: #/(e2e-[a-f0-9-]+)(?:…|\.{3})?/#), id.1.count >= 16
            else { return [] }
            let matches = [target, peer].filter { $0.hasPrefix(id.1) }
            guard matches.count == 1 else { return [] }
            rows.append(Row(name: matches[0], selected: row.1 == ">", running: row.2 == "●"))
        }
        let running = rows.filter(\.running).count
        guard rows.count == 2, Set(rows.map(\.name)) == Set([target, peer]),
            rows.filter(\.selected).count == 1, summaries == [[running, 2 - running]]
        else { return [] }
        return rows
    }
}

struct DashboardFailure: Error, CustomStringConvertible {
    let description: String
    init(_ description: String) { self.description = description }
}
