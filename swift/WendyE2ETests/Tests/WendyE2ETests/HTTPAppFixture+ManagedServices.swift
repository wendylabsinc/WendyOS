import Foundation
import WendyE2ETesting

extension HTTPAppFixture {
    static func taskStartTicks(_ pid: Int) throws -> UInt64 {
        let line = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
        return try taskStartTicks(line, pid: pid)
    }

    static func taskStartTicks(_ line: String, pid: Int) throws -> UInt64 {
        guard let end = line.lastIndex(of: ")") else {
            throw AppTerminalError("Malformed task stat")
        }
        let fields = line[line.index(after: end)...].split(whereSeparator: \.isWhitespace)
        guard fields.count > 19, let ticks = UInt64(fields[19]), ticks > 0 else {
            throw AppTerminalError("Missing task start time")
        }
        return ticks
    }

    static func requireServiceListener(_ cli: WendyE2ESession, port: Int, pid: Int) async throws {
        let listing = try await cli.run(
            executable: "/usr/bin/env",
            arguments: ["ss", "-Hltnp", "sport = :\(port)"],
            timeoutSeconds: 10,
            requireUTF8: true
        )
        try listing.requireSuccess()
        let rows = listing.stdout.split(separator: "\n")
        guard rows.count == 1, rows[0].contains("pid=\(pid),") else {
            throw AppTerminalError("Unexpected listener on port \(port)")
        }
    }

    static func managedServicePIDs(
        _ text: String,
        app: String,
        roles: Set<String>
    ) throws -> [String: Int] {
        let rows = text.split(separator: "\n").map { $0.split(whereSeparator: \.isWhitespace) }
        guard rows.first == ["TASK", "PID", "STATUS"] else {
            throw AppTerminalError("Missing ctr task table")
        }
        var result: [String: Int] = [:]
        for row in rows.dropFirst() {
            guard row.count == 3, row[0] != app else {
                throw AppTerminalError("Invalid grouped task table")
            }
            guard row[0].hasPrefix(app + "_") else { continue }
            let role = String(row[0].dropFirst(app.count + 1))
            guard row[2] == "RUNNING", let pid = Int(row[1]), pid > 1, result[role] == nil
            else { throw AppTerminalError("Invalid Compose task for " + role) }
            result[role] = pid
        }
        guard Set(result.keys) == roles, Set(result.values).count == roles.count else {
            throw AppTerminalError("Incorrect running service set")
        }
        return result
    }

    static func managedServiceResponse(
        _ cli: WendyE2ESession,
        port: Int
    ) async throws -> HTTPAppFixture.Response {
        let deadline = ContinuousClock.now.advanced(by: .seconds(10))
        while true {
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: [
                    "curl", "--silent", "--show-error",
                    "--noproxy", "*", "--max-time", "2", "--write-out", "\n%{http_code}",
                    "http://127.0.0.1:\(port)/ready",
                ],
                timeoutSeconds: 4,
                requireUTF8: true
            )
            if result.status.exitCode == 7, ContinuousClock.now < deadline {
                try await Task.sleep(for: .milliseconds(200))
                continue
            }
            try result.requireSuccess()
            guard result.stdout.hasSuffix("\n200") else {
                throw AppTerminalError("Expected HTTP 200 on port \(port)")
            }
            return try JSONDecoder().decode(
                HTTPAppFixture.Response.self,
                from: Data(result.stdout.dropLast(4).utf8)
            )
        }
    }

}
