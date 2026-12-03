package import Foundation

extension WendyE2ECoverage {
    /// Both graceful exits and every CLI invocation must account for exactly one native counter file.
    package static func validateLifetimes(record: [String: Any], source: [String: Any], native: URL) throws {
        guard let lives = record["agentLifetimes"] as? [[String: Any]], lives.count == 2,
            let binaries = source["binaries"] as? [String: [String: Any]],
            let hash = binaries["wendy-agent"]?["sha256"] as? String, hash.count == 64,
            hash.allSatisfy(\.isHexDigit), record["agentPID"] == nil, record["agentExported"] == nil
        else { throw failure("Missing scenario Agent lifetimes or binary identity") }

        var secondHash = hash
        if let replacement = source["agentUpdateBinary"] {
            guard let binary = replacement as? [String: String], let digest = binary["sha256"],
                digest.count == 64, digest.allSatisfy(\.isHexDigit), digest != hash
            else { throw failure("Invalid replacement Agent identity") }
            secondHash = digest
        }
        try validateNative([native])
        let invocations = try checkCLICounters(native)
        var cli = Set<Int>()
        for start in try files(native, prefix: "invocation.") {
            guard let pid = Int(start.lastPathComponent.components(separatedBy: ".")[1]), pid > 1,
                cli.insert(pid).inserted else { throw failure("Ambiguous CLI participant") }
        }
        guard invocations > 0 else { throw failure("Lifecycle used no recorded CLI") }
        var counters: [Int: (meta: String, time: Int64)] = [:]
        for file in try files(native, prefix: "covcounters.") {
            let fields = file.lastPathComponent.components(separatedBy: ".")
            guard let pid = Int(fields[2]), let time = Int64(fields[3]), counters[pid] == nil else {
                throw failure("Duplicate native process counter")
            }
            counters[pid] = (fields[1], time)
        }
        let cliMeta = Set(cli.compactMap { counters[$0]?.meta })
        var agents = Set<Int>()
        var agentMeta = Set<String>()
        var lastExit: Int64 = 0
        for (index, life) in lives.enumerated() {
            guard life["ordinal"] as? Int == index + 1, life["sha256"] as? String == (index == 0 ? hash : secondHash),
                life["reaped"] as? Bool == true, life["exitStatus"] as? Int == 0,
                let ticks = life["startTicks"] as? UInt64, ticks > 0,
                let pid = life["pid"] as? Int, pid > 1, !cli.contains(pid), agents.insert(pid).inserted,
                let start = life["registeredNs"] as? Int64, let end = life["reapedNs"] as? Int64,
                start > lastExit, let counter = counters[pid], start <= counter.time, counter.time <= end else { throw failure("Unmatched, overlapping or unreaped Agent lifetime") }
            agentMeta.insert(counter.meta)
            lastExit = end
        }
        guard Set(counters.keys) == cli.union(agents), cliMeta.count == 1, agentMeta.count == 1,
            agentMeta.isDisjoint(with: cliMeta) else { throw failure("Native CLI/Agent participants differ") }
    }
}
