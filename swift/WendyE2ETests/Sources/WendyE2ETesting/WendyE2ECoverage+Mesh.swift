package import Foundation

/// Supplied by the issued-mesh fixture from its measured boot and ownership receipts.
package struct MeshAgentIdentity: Codable, Equatable, Sendable {
    package let role: String
    package let generation: UUID
    package let boot: UUID
    /// Digest of the fixture owner receipt for this measured QEMU process and private channel.
    package let channel: String
    package let pid: Int
    package let startTicks: UInt64
    package let executableSHA256: String
    package let sourceID: String
}

package struct MeshNativeFile: Codable, Sendable {
    package let bytes: Int
    package let sha256: String
}

/// Identity observations bracket the guest-local control call. Times are guest Unix nanoseconds.
package struct MeshAgentReply: Codable, Sendable {
    package let before: MeshAgentIdentity
    package let after: MeshAgentIdentity
    package let socketPID: Int
    package let interval: UUID
    package let operation: String
    package let startedNs: Int64
    package let finishedNs: Int64
    package let files: [String: MeshNativeFile]

    func check(_ expected: MeshAgentIdentity, interval: UUID, operation: String) throws {
        guard before == expected, after == expected, socketPID == expected.pid,
            self.interval == interval, self.operation == operation, startedNs > 0,
            finishedNs >= startedNs
        else {
            throw WendyE2ECoverage.failure("Mesh Agent identity or control acknowledgement changed")
        }
    }

    /// Check names before constructing any paths from a channel reply.
    func nativeNames() throws -> (counter: String, meta: String) {
        guard files.count == 2,
            let counter = files.keys.first(where: { $0.hasPrefix("covcounters.") })
        else {
            throw WendyE2ECoverage.failure("Expected one explicit Agent counter and its metadata")
        }
        let fields = counter.components(separatedBy: ".")
        guard fields.count == 4, fields[1].count == 32, fields[1].utf8.allSatisfy(isLowerHex),
            fields[2] == String(socketPID), let time = Int64(fields[3]), fields[3] == String(time),
            (startedNs...finishedNs).contains(time), files["covmeta." + fields[1]] != nil,
            files.values.allSatisfy({
                (1...64 * 1024 * 1024).contains($0.bytes) && isDigest($0.sha256)
            })
        else { throw WendyE2ECoverage.failure("Invalid guest native manifest or export timestamp") }
        return (counter, "covmeta." + fields[1])
    }
}

/// Each call uses only its registered private channel and closes/drains the transfer before returning.
package protocol MeshAgentCoverageAdapter: Sendable {
    var participants: [MeshAgentIdentity] { get }
    func reset(_ agent: MeshAgentIdentity, interval: UUID) throws -> MeshAgentReply
    func export(
        _ agent: MeshAgentIdentity,
        interval: UUID,
        into staging: URL
    ) throws -> MeshAgentReply
}

private func isLowerHex(_ byte: UInt8) -> Bool {
    (48...57).contains(byte) || (97...102).contains(byte)
}
private func isDigest(_ value: String) -> Bool {
    value.utf8.count == 64 && value.utf8.allSatisfy(isLowerHex)
}

extension WendyE2ECoverage {
    package static let meshCase =
        "WendyNetPeerTests/forwards to a discovered Wendy Net publisher and withdraws it while the peer survives()"

    private static func checkMeshPair(_ pair: [MeshAgentIdentity], source: [String: Any]) throws {
        let binaries = source["binaries"] as? [String: [String: String]]
        guard pair.map(\.role) == ["A", "B"], pair[0].generation == pair[1].generation,
            pair[0].boot != pair[1].boot, pair[0].channel != pair[1].channel,
            source["guestAgents"] as? Bool == true, source["scenarioAgent"] == nil,
            source["agentUpdateBinary"] == nil,
            Set((source["packages"] as? [String: [String]])?.keys.map { $0 } ?? []) == [
                "wendy", "wendy-agent",
            ],
            pair.allSatisfy({ agent in
                agent.pid > 1 && agent.startTicks > 0 && isDigest(agent.channel)
                    && isDigest(agent.executableSHA256)
                    && agent.executableSHA256 == binaries?["wendy-agent"]?["sha256"]
                    && isDigest(agent.sourceID) && agent.sourceID == source["sourceID"] as? String
            })
        else {
            throw failure(
                "Expected the two owned boots and channels running the prepared covered Agent"
            )
        }
    }

    private static func jsonReply(_ reply: MeshAgentReply) throws -> Any {
        try JSONSerialization.jsonObject(with: JSONEncoder().encode(reply))
    }

    private static func replies(_ value: Any?) throws -> [MeshAgentReply] {
        guard let rows = value as? [[String: Any]], rows.count == 2 else {
            throw failure("Missing guest Agent pair")
        }
        return try JSONDecoder().decode(
            [MeshAgentReply].self,
            from: JSONSerialization.data(withJSONObject: rows)
        )
    }

    static func resetMesh(
        _ adapter: any MeshAgentCoverageAdapter,
        source: [String: Any],
        record: inout [String: Any]
    ) throws {
        let pair = adapter.participants
        try checkMeshPair(pair, source: source)
        let interval = UUID()
        var replies: [Any] = []
        for agent in pair {
            let reply = try adapter.reset(agent, interval: interval)
            try reply.check(agent, interval: interval, operation: "reset")
            guard reply.files.isEmpty else { throw failure("Unexpected files at guest reset") }
            replies.append(try jsonReply(reply))
            record["guestResets"] = replies
        }
    }

    static func exportMesh(
        _ adapter: any MeshAgentCoverageAdapter,
        native: URL,
        record: inout [String: Any]
    ) throws {
        let resets = try replies(record["guestResets"])
        guard adapter.participants == resets.map(\.before) else {
            throw failure("Guest registration changed after reset")
        }
        var exports: [Any] = []
        var firstError: (any Error)?
        for reset in resets {
            do {
                let staging = native.deletingLastPathComponent().appendingPathComponent(
                    UUID().uuidString
                )
                try FileManager.default.createDirectory(
                    at: staging,
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
                defer {
                    do { try FileManager.default.removeItem(at: staging) }
                    catch { firstError = firstError ?? error }
                }
                let reply = try adapter.export(
                    reset.before,
                    interval: reset.interval,
                    into: staging
                )
                try reply.check(reset.before, interval: reset.interval, operation: "export")
                guard reply.startedNs >= reset.finishedNs else {
                    throw failure("Guest export precedes reset")
                }
                let names = try reply.nativeNames()
                guard
                    Set(try FileManager.default.contentsOfDirectory(atPath: staging.path))
                        == Set(reply.files.keys)
                else { throw failure("Unexpected guest transfer inventory") }
                for name in [names.meta, names.counter] {
                    let staged = staging.appendingPathComponent(name)
                    let target = native.appendingPathComponent(name)
                    let manifest = reply.files[name]!
                    try checkMeshFile(staged, manifest)
                    if name == names.meta && FileManager.default.fileExists(atPath: target.path) {
                        try checkMeshFile(target, manifest)
                    } else {
                        // Exclusive, including when a guest collides with a runner counter basename.
                        try FileManager.default.copyItem(at: staged, to: target)
                    }
                }
                exports.append(try jsonReply(reply))
            } catch { firstError = firstError ?? error }
        }
        record["guestExports"] = exports
        if let firstError { throw firstError }
    }

    private static func checkMeshFile(_ url: URL, _ file: MeshNativeFile) throws {
        let attributes = try FileManager.default.attributesOfItem(atPath: url.path)
        guard attributes[.type] as? FileAttributeType == .typeRegular,
            attributes[.size] as? Int == file.bytes,
            attributes[.referenceCount] as? Int == 1
        else { throw failure("Guest native file type, links or length differ") }
        let process = Process()
        #if os(macOS)
            process.executableURL = URL(fileURLWithPath: "/usr/bin/shasum")
            process.arguments = ["-a", "256"]
        #else
            process.executableURL = URL(fileURLWithPath: "/usr/bin/sha256sum")
        #endif
        let input = try FileHandle(forReadingFrom: url)
        defer { try? input.close() }
        process.standardInput = input
        let output = Pipe()
        process.standardOutput = output
        try process.run()
        process.waitUntilExit()
        let digest = String(
            decoding: output.fileHandleForReading.readDataToEndOfFile(),
            as: UTF8.self
        ).split(separator: " ").first
        guard process.terminationReason == .exit, process.terminationStatus == 0,
            digest == Substring(file.sha256)
        else { throw failure("Guest native SHA-256 differs from the export manifest") }
    }

    package static func validateMesh(
        record: [String: Any],
        source: [String: Any],
        native: URL
    ) throws {
        guard record["test"] as? String == meshCase,
            record["sourceID"] as? String == source["sourceID"] as? String,
            record["agentPID"] == nil, record["agentExported"] == nil,
            record["agentLifetimes"] == nil
        else { throw failure("Unexpected guest capture identity or mixed Agent ownership") }
        let resets = try replies(record["guestResets"])
        let exports = try replies(record["guestExports"])
        try checkMeshPair(resets.map(\.before), source: source)
        let interval = resets[0].interval
        var guestCounters = Set<String>()
        var guestMeta = Set<String>()
        for (reset, export) in zip(resets, exports) {
            try reset.check(reset.before, interval: interval, operation: "reset")
            try export.check(reset.before, interval: interval, operation: "export")
            let names = try export.nativeNames()
            guard reset.files.isEmpty, reset.finishedNs <= export.startedNs,
                guestCounters.insert(names.counter).inserted
            else { throw failure("Ambiguous guest export") }
            guestMeta.insert(names.meta)
            for (name, manifest) in export.files {
                try checkMeshFile(native.appendingPathComponent(name), manifest)
            }
        }

        // Match runner invocations only against the remaining counter files, even for equal kernel PIDs.
        try validateNative([native])
        let inventory = Set(try FileManager.default.contentsOfDirectory(atPath: native.path))
        var remaining = Set(inventory.filter { $0.hasPrefix("covcounters.") }).subtracting(
            guestCounters
        )
        let markers = inventory.filter { $0.hasPrefix("invocation.") }
        var cliMeta = Set<String>()
        var cliPIDs = Set<Int>()
        for marker in markers {
            let fields = marker.components(separatedBy: ".")
            guard fields.count == 3, let pid = Int(fields[1]), pid > 1,
                cliPIDs.insert(pid).inserted,
                let start = Int64(fields[2]), start > 0
            else { throw failure("Malformed CLI invocation") }
            let matches = remaining.filter {
                let counter = $0.components(separatedBy: ".")
                return counter[2] == fields[1] && (Int64(counter[3]) ?? -1) >= start
            }
            guard matches.count == 1, let name = matches.first else {
                throw failure("Missing or ambiguous CLI counter")
            }
            cliMeta.insert("covmeta." + name.components(separatedBy: ".")[1])
            remaining.remove(name)
        }
        guard !markers.isEmpty, remaining.isEmpty, guestMeta.count == 1, cliMeta.count == 1,
            guestMeta.isDisjoint(with: cliMeta),
            inventory.count == markers.count * 2 + guestCounters.count + guestMeta.count
                + cliMeta.count
        else { throw failure("Unaccounted native files or participants in guest scenario") }
    }
}
