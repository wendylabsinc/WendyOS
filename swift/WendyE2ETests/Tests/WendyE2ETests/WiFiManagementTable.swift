#if os(Linux) || os(macOS)
    import Foundation

    struct WiFiManagementTable {
        struct Row: Equatable {
            let ssid: String
            let known, connected, selected: Bool
        }
        let rows: [Row]

        init?(
            _ lines: [String],
            secured: String,
            peer: String,
            ranking: Bool = false,
            message: String? = nil,
            allowCleared: Bool = false
        ) {
            let pattern = #"^ (SSID) +(Known) +(Status) +(Security) +(Signal) *$"#
            let headers = lines.indices.filter {
                lines[$0].range(of: pattern, options: .regularExpression) != nil
            }
            guard headers.count == 1, let index = headers.first else { return nil }
            let header = lines[index]
            let columns = ["SSID", "Known", "Status", "Security", "Signal"].compactMap { label in
                header.range(of: label).map {
                    header.distance(from: header.startIndex, to: $0.lowerBound)
                }
            }
            guard columns.count == 5 else { return nil }
            var content = lines.dropFirst(index + 1).map {
                String($0.reversed().drop(while: { $0 == " " }).reversed())
            }.filter { !$0.isEmpty }
            let footers =
                ranking
                ? ["rank mode: ↑/↓ reorder · enter commit · esc cancel"]
                : [
                    "↑/↓ move · enter connect · / filter · r rank · n new · f forget · q quit",
                    "type to filter · ↑/↓ move · enter connect · esc cancel",
                ]
            guard let footer = content.popLast(), footers.contains(footer) else { return nil }
            if let message {
                if content.last == message {
                    content.removeLast()
                } else if !allowCleared {
                    return nil
                }
            } else if let last = content.last,
                ["Connected to " + secured + ".", "Connected to " + peer + "."].contains(last)
            {
                content.removeLast()
            }
            var parsed: [Row] = []
            for line in content {
                let cells = Array(line)
                func field(_ i: Int) -> String {
                    let end =
                        i + 1 == columns.count ? cells.count : min(columns[i + 1], cells.count)
                    return String(cells[min(columns[i], end)..<end]).trimmingCharacters(
                        in: .whitespaces
                    )
                }
                let ssid = field(0)
                let known = field(1)
                let status = field(2)
                let security = field(3)
                let signal = field(4)
                guard cells.first == " " || cells.first == ">", [secured, peer].contains(ssid),
                    !parsed.contains(where: { $0.ssid == ssid }),
                    security == (ssid == secured ? "WPA2" : "Open"),
                    ["", "★"].contains(known), ["", "Connected"].contains(status),
                    signal.isEmpty
                        || signal.range(of: #"^(?:[1-9][0-9]?|100)%$"#, options: .regularExpression)
                            != nil
                else { return nil }
                parsed.append(
                    Row(
                        ssid: ssid,
                        known: known == "★",
                        connected: status == "Connected",
                        selected: cells.first == ">"
                    )
                )
            }
            rows = parsed
        }

        func matches(_ names: Set<String>, known: Set<String>, connected: Set<String>) -> Bool {
            Set(rows.map(\.ssid)) == names && Set(rows.filter(\.known).map(\.ssid)) == known
                && Set(rows.filter(\.connected).map(\.ssid)) == connected
        }
    }
#endif
