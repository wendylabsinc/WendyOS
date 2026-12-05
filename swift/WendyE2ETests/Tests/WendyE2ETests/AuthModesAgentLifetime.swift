import Foundation

/// Native receipt validation for an actual owned process, independent of how
/// many normal starts a scenario needs. These controls collect no Go coverage.
enum AuthModesAgentLifetime {
    enum Failure: Error { case invalidLifetime, unmatchedCounter }

    static func counter(
        files: [String],
        pid: Int32,
        startTicks: UInt64,
        registeredNs: Int64,
        reapedNs: Int64
    ) throws -> (file: String, metadata: String) {
        guard pid > 1, startTicks > 0, registeredNs > 0, reapedNs >= registeredNs else {
            throw Failure.invalidLifetime
        }
        let matches = files.filter { name in
            let parts = name.split(separator: ".", omittingEmptySubsequences: false)
            return parts.count >= 3 && parts[0] == "covcounters" && parts[2] == String(pid)
        }
        guard matches.count == 1, let file = matches.first else { throw Failure.unmatchedCounter }
        let fields = file.split(separator: ".", omittingEmptySubsequences: false)
        guard fields.count == 4, fields[1].count == 32, fields[1].allSatisfy(\.isHexDigit),
            let timestamp = Int64(fields[3]), timestamp >= registeredNs, timestamp <= reapedNs
        else { throw Failure.unmatchedCounter }
        return (file, String(fields[1]))
    }
}
