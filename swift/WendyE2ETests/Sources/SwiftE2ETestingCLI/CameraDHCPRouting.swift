import Foundation

/// Linux iproute2 dumps for one interface namespace and address family.
enum CameraDHCPRouting {
    struct Invalid: Error, CustomStringConvertible {
        let description: String
        init(_ text: String) { description = text }
    }

    static func check(
        namespace: String,
        family: String,
        routes: [[String: Any]],
        rules: [String],
        requireAgent: () throws -> Void
    ) throws {
        guard ["-4", "-6"].contains(family), !routes.isEmpty else {
            throw Invalid("Missing \(namespace) \(family) routing inventory")
        }
        var expected = ["0: from all lookup local", "32766: from all lookup main"]
        if family == "-4" { expected.append("32767: from all lookup default") }
        var policy = [[String: Any]]()
        for row in routes {
            guard let dst = row["dst"] as? String, !dst.isEmpty,
                Set(["gateway", "via", "nhid", "nexthops"]).isDisjoint(with: row.keys)
            else { throw Invalid("External or incomplete route in \(namespace) \(family): \(row)") }
            let table = row["table"].map { String(describing: $0) }
            if ["default", "0.0.0.0/0", "::/0"].contains(dst) || table == "18867" {
                var normalized = row
                normalized["table"] = table
                policy.append(normalized)
            }
        }
        if !policy.isEmpty {
            var allowed: [String: Any] = [
                "type": "local", "dst": "default", "dev": "lo", "table": "18867", "scope": "host",
                "flags": [String](),
            ]
            let route = policy[0] as NSDictionary
            let ordinary = route.isEqual(to: allowed)
            allowed["protocol"] = "boot"
            guard namespace == "camagent", family == "-4", policy.count == 1,
                ordinary || route.isEqual(to: allowed)
            else {
                throw Invalid("Unexpected policy route in \(namespace) \(family): \(policy)")
            }
            try requireAgent()
            expected.insert("18864: from all fwmark 0x40000000/0x40000000 lookup 18867", at: 1)
        }
        guard rules == expected else {
            throw Invalid("Unexpected policy rules in \(namespace) \(family): \(rules)")
        }
    }
}
