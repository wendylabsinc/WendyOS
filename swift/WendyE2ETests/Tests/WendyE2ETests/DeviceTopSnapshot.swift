import Foundation
import WendyE2ETesting

/// Cross-check the CLI snapshots against the Linux kernel and the exact Compose tasks.
enum DeviceTopSnapshot {
    struct Service: Codable {
        let pid: Int
        let cgroup: String
        let anonBytes, currentBytes, peakBytes, cpuUsec: Int
    }

    struct Facts: Codable {
        let cpuCount, memTotalBytes: Int
        let services: [String: Service]
    }

    private static func check(_ ok: Bool, _ message: String) throws {
        guard ok else { throw AppTerminalError(message) }
    }

    static func sample(_ cli: WendyE2ESession, app: String, state: String) async throws -> Facts {
        func ctr(_ args: [String]) async throws -> String {
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: HTTPAppFixture.managedContainerd + args,
                timeoutSeconds: 5,
                requireUTF8: true
            )
            try result.requireSuccess()
            return result.stdout
        }
        let roles: Set<String> = ["web", "sibling"]
        let inventory = try await ctr(["containers", "list", "-q"]).split(separator: "\n").map(
            String.init
        )
        let owned = inventory.filter { $0 == app || $0.hasPrefix(app + "_") }
        try check(
            owned.count == 2 && Set(owned) == Set(roles.map { app + "_" + $0 }),
            "Incorrect owned container inventory"
        )
        let tasks = try await HTTPAppFixture.managedServicePIDs(
            ctr(["tasks", "list"]),
            app: app,
            roles: state == "running" ? roles : []
        )
        var services: [String: Service] = [:]
        func read(_ path: String) throws -> String {
            try String(contentsOfFile: path, encoding: .utf8)
        }
        func number(_ string: Substring) throws -> Int {
            guard let value = Int(string), value >= 0 else {
                throw AppTerminalError("Invalid kernel counter")
            }
            return value
        }
        func field(_ text: String, _ key: String) throws -> Int {
            let rows = text.split(separator: "\n").map { $0.split(whereSeparator: \.isWhitespace) }
                .filter { $0.first == Substring(key) }
            guard rows.count == 1, rows[0].count == 2 else {
                throw AppTerminalError("Invalid kernel field " + key)
            }
            return try number(rows[0][1])
        }
        for (role, pid) in tasks {
            let memberships = try read("/proc/\(pid)/cgroup").split(separator: "\n").filter {
                $0.hasPrefix("0::/")
            }
            try check(memberships.count == 1, "Missing unified task cgroup")
            let membership = String(memberships[0].dropFirst(3))
            let base = "/sys/fs/cgroup" + membership + "/"
            try check(
                try read(base + "cgroup.procs").split(separator: "\n").contains(
                    Substring(String(pid))
                ),
                "Task outside its cgroup"
            )
            let cpu = try read(base + "cpu.stat")
            let anon = try field(read(base + "memory.stat"), "anon")
            let current = try number(
                Substring(
                    read(base + "memory.current").trimmingCharacters(in: .whitespacesAndNewlines)
                )
            )
            let peak = try number(
                Substring(
                    read(base + "memory.peak").trimmingCharacters(in: .whitespacesAndNewlines)
                )
            )
            try check(
                try 0 < anon && anon <= current && current <= peak && field(cpu, "usage_usec") > 0,
                "Invalid cgroup counters"
            )
            services[role] = try Service(
                pid: pid,
                cgroup: membership,
                anonBytes: anon,
                currentBytes: current,
                peakBytes: peak,
                cpuUsec: field(cpu, "user_usec") + field(cpu, "system_usec")
            )
        }
        try check(
            Set(services.values.map(\.cgroup)).count == services.count,
            "Services share a cgroup"
        )
        let memory = try read("/proc/meminfo").split(separator: "\n").filter {
            $0.hasPrefix("MemTotal:")
        }
        let fields = memory.first?.split(whereSeparator: \.isWhitespace) ?? []
        try check(
            memory.count == 1 && fields.count == 3 && fields[0] == "MemTotal:" && fields[2] == "kB",
            "Invalid host memory"
        )
        let total = try number(fields[1]) * 1024
        let cpus = try read("/proc/stat").split(separator: "\n").filter {
            $0.range(of: #"^cpu[0-9]+ "#, options: .regularExpression) != nil
        }.count
        try check(total > 0 && cpus > 0, "Missing host counters")
        return Facts(cpuCount: cpus, memTotalBytes: total, services: services)
    }

    /// Convert one rounded CLI memory size back to its possible byte range.
    static func bytes(_ amount: String, _ unit: String) throws -> ClosedRange<Int> {
        let scales = ["B": 1, "kB": 1000, "MB": 1_000_000, "GB": 1_000_000_000]
        guard let scale = scales[unit],
            amount.range(
                of: unit == "B" ? #"^[0-9]+$"# : #"^[0-9]+\.[0-9]$"#,
                options: .regularExpression
            ) != nil,
            let digits = Int(amount.replacingOccurrences(of: ".", with: "")),
            digits <= (Int.max - scale) / scale
        else { throw AppTerminalError("Invalid printed memory size") }
        let center = digits * scale / (scale == 1 ? 1 : 10)
        try check(
            (scale == 1 || center >= scale) && (unit == "GB" || center <= 1000 * scale),
            "Incorrect memory unit"
        )
        return (center - scale / 20)...(center + scale / 20)
    }

    static func verify(
        app: String,
        state: String,
        before: Facts,
        after: Facts,
        json: String,
        plain: String
    ) throws {
        try check(before.services.keys == after.services.keys, "Task roles changed across samples")
        var bounds: [String: ClosedRange<Int>] = [:]
        for (role, s) in after.services {
            guard let old = before.services[role], old.pid == s.pid, old.cgroup == s.cgroup,
                old.cpuUsec <= s.cpuUsec
            else {
                throw AppTerminalError("Service identity or CPU counter changed: " + role)
            }
            bounds[role] = min(old.anonBytes, s.anonBytes)...s.peakBytes
        }
        let group = bounds.values.reduce(0...0) {
            ($0.lowerBound + $1.lowerBound)...($0.upperBound + $1.upperBound)
        }
        bounds["group"] = group
        func percent(_ value: Double?) throws -> Double {
            guard let value, value.isFinite, (0...100).contains(value) else {
                throw AppTerminalError("Invalid CPU percentage")
            }
            return value
        }
        typealias Object = [String: Any]
        func numeric(_ field: Any?, integer: Bool) throws -> NSNumber {
            guard let n = field as? NSNumber else {
                throw AppTerminalError("Expected numeric JSON field")
            }
            let type = String(cString: n.objCType)
            try check(
                type != "c" && (!integer || !["f", "d"].contains(type)),
                "Incorrect JSON number type"
            )
            return n
        }
        guard let snapshot = try JSONSerialization.jsonObject(with: Data(json.utf8)) as? Object,
            let host = snapshot["host"] as? Object,
            let containers = snapshot["containers"] as? [Object]
        else { throw AppTerminalError("Missing host or container array") }
        let total = after.memTotalBytes
        try check(
            try numeric(host["cpuCount"], integer: true).intValue == after.cpuCount
                && numeric(host["memTotalBytes"], integer: true).intValue == total
                && (1...total).contains(numeric(host["memUsedBytes"], integer: true).intValue),
            "Host counters differ from kernel"
        )
        _ = try percent(numeric(host["cpuPercent"], integer: false).doubleValue)
        let rows = try containers.filter { item in
            guard let name = item["name"] as? String else {
                throw AppTerminalError("Missing container name")
            }
            return name.split(separator: " ").first == Substring(app) || name.hasPrefix(app + "_")
        }
        guard rows.count == 1, let row = rows.first, row["name"] as? String == app + " [group]",
            row["state"] as? String == state,
            try group.contains(numeric(row["memBytes"], integer: true).intValue)
        else { throw AppTerminalError("Incorrect JSON group, state or memory") }
        let groupRate = try percent(numeric(row["cpuPercent"], integer: false).doubleValue)
        try check(state == "running" || groupRate == 0, "Stopped group reports CPU")
        try check(!plain.contains("\u{1B}"), "Terminal escape in piped output")
        let lines = plain.split(separator: "\n").map {
            $0.split(whereSeparator: \.isWhitespace).map(String.init)
        }.filter { !$0.isEmpty }
        let hosts = lines.filter { $0.first == "CPU:" }
        guard hosts.count == 1, let h = hosts.first, h.count == 8, h[1].hasSuffix("%"),
            h[2] == "MEM:", h[5] == "/"
        else {
            throw AppTerminalError("Malformed host line")
        }
        _ = try percent(Double(h[1].dropLast()))
        try check(
            try bytes(h[6], h[7]).contains(total) && bytes(h[3], h[4]).overlaps(1...total),
            "Printed host memory differs from kernel"
        )
        guard let header = lines.firstIndex(of: ["APP", "STATE", "CPU%", "MEM"]) else {
            throw AppTerminalError("Missing process table")
        }
        let table = lines.suffix(from: header + 1)
        let indices = table.indices.filter {
            table[$0][0] == app || table[$0][0].hasPrefix(app + "_")
        }
        guard indices.count == 1, let i = indices.first, table[i].prefix(2) == [app, "[group]"]
        else { throw AppTerminalError("Missing or repeated plain group") }
        var entries = ["group": Array(table[i].dropFirst(2))]
        for line in table.suffix(from: i + 1).prefix(while: { $0[0] == "↳" }) {
            guard line.count >= 2, entries[line[1]] == nil else {
                throw AppTerminalError("Malformed or repeated service row")
            }
            entries[line[1]] = Array(line.dropFirst(2))
        }
        try check(
            Set(entries.keys) == ["group", "web", "sibling"],
            "Incorrect plain group membership"
        )
        var rates: [String: Double] = [:]
        var memory: [String: ClosedRange<Int>] = [:]
        for (name, fields) in entries {
            if state == "stopped" {
                try check(fields == ["stopped", "—", "—"], "Invalid stopped metrics")
            } else {
                guard fields.count == 4, fields[0] == state, let expected = bounds[name] else {
                    throw AppTerminalError("Malformed running row")
                }
                rates[name] = try percent(Double(fields[1]))
                let printed = try bytes(fields[2], fields[3])
                try check(
                    printed.overlaps(expected),
                    "Printed memory outside cgroup bounds: " + name
                )
                memory[name] = printed
            }
        }
        if state == "running" {
            let idle = after.services.filter {
                before.services[$0.key]?.cpuUsec == $0.value.cpuUsec
            }
            for role in idle.keys { try check(rates[role] == 0, "Idle service reports CPU") }
            try check(idle.count != 2 || groupRate == 0, "Idle group reports CPU")
            guard let web = memory["web"], let sibling = memory["sibling"],
                let printed = memory["group"],
                let w = rates["web"], let s = rates["sibling"], let g = rates["group"]
            else { throw AppTerminalError("Missing running metrics") }
            try check(
                printed.overlaps(
                    (web.lowerBound + sibling.lowerBound)...(web.upperBound + sibling.upperBound)
                ),
                "Group memory differs from services"
            )
            try check(
                abs((10 * g).rounded() - (10 * w).rounded() - (10 * s).rounded()) <= 1,
                "Group CPU differs from services"
            )
        }
    }
}
