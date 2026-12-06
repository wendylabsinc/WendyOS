import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

/// Auth-only fixed-/config handoff in an externally provisioned private mount
/// namespace. The stock Swift runner and its owned children inherit that scope.
actor AuthModesSeedFixture {
    struct Descriptor: Decodable, Sendable {
        let disposable: Bool
        let outerMountNamespace, innerMountNamespace: String
        let outerSentinel: String
    }

    enum Failure: Error {
        case unsupported, invalidScope, changedSeed, unexpectedPartitionContent
    }

    let descriptor: Descriptor
    let artifacts: URL
    let partition = URL(fileURLWithPath: "/config")
    let source = URL(fileURLWithPath: "/config/trusted-keys.json")
    private var written: [Data] = []

    // Reused with pW's approval: introduced in AgentLifecycleFixture.swift
    // at 91b996f3586f174553520bca352806330caf00e5; source verified at
    // 2b3518f1de5d0894b38fd771901bf0761a91042a. Supplied IDs only; actual
    // /proc reads and the /config mount proof remain this fixture's duty.
    static func privateNamespace(_ kind: String, current: String, outer: String) -> Bool {
        let pattern = "^" + kind + #":\[[1-9][0-9]*\]$"#
        return current != outer
            && current.range(of: pattern, options: .regularExpression) == current
                .startIndex..<current.endIndex
            && outer.range(of: pattern, options: .regularExpression) == outer
                .startIndex..<outer.endIndex
    }

    init(artifacts: URL) throws {
        #if os(Linux)
            guard geteuid() != 0, WendyE2EMachine.cli.isLocal, WendyE2EMachine.agent.isLocal,
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                    == "true"
            else { throw Failure.invalidScope }
            guard
                let path = ProcessInfo.processInfo.environment[
                    "WENDY_E2E_AUTH_MODES_SEED_FIXTURE"
                ], !path.isEmpty
            else { throw Failure.invalidScope }
            descriptor = try JSONDecoder().decode(
                Descriptor.self,
                from: Data(contentsOf: URL(fileURLWithPath: path))
            )
            self.artifacts = artifacts
            try Self.verifyScope(descriptor)
            try #require(FileManager.default.contentsOfDirectory(atPath: "/config").isEmpty)
        #else
            throw Failure.unsupported
        #endif
    }

    private static func verifyScope(_ descriptor: Descriptor) throws {
        #if os(Linux)
            let current = try FileManager.default.destinationOfSymbolicLink(
                atPath: "/proc/self/ns/mnt"
            )
            guard descriptor.disposable,
                privateNamespace("mnt", current: current, outer: descriptor.outerMountNamespace),
                current == descriptor.innerMountNamespace,
                !descriptor.outerSentinel.isEmpty, !descriptor.outerSentinel.contains("/")
            else { throw Failure.invalidScope }
            let attributes = try FileManager.default.attributesOfItem(atPath: "/config")
            guard attributes[.type] as? FileAttributeType == .typeDirectory,
                (attributes[.posixPermissions] as? NSNumber)?.intValue == 0o700,
                (attributes[.ownerAccountID] as? NSNumber)?.uint32Value == geteuid(),
                !FileManager.default.fileExists(atPath: "/config/" + descriptor.outerSentinel)
            else { throw Failure.invalidScope }
            let mountInfo = try String(contentsOfFile: "/proc/self/mountinfo", encoding: .utf8)
            let privateConfig = mountInfo.split(whereSeparator: \.isNewline).contains { line in
                let halves = line.components(separatedBy: " - ")
                guard halves.count == 2 else { return false }
                let left = halves[0].split(whereSeparator: \.isWhitespace)
                let right = halves[1].split(whereSeparator: \.isWhitespace)
                guard left.count >= 6, left[4] == "/config", right.first == "tmpfs" else {
                    return false
                }
                return Set(left[5].split(separator: ",")).isSuperset(of: [
                    "nodev", "nosuid", "noexec",
                ])
            }
            guard privateConfig else { throw Failure.invalidScope }
        #else
            throw Failure.unsupported
        #endif
    }

    func write(_ data: Data) throws {
        try Self.verifyScope(descriptor)
        if FileManager.default.fileExists(atPath: source.path) {
            guard written.contains(try Data(contentsOf: source)) else { throw Failure.changedSeed }
        }
        try AuthModesDirectCLI.requirePublic(data, Data())
        written.append(data)
        try data.write(to: source, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: source.path)
    }

    func hashSource(_ cli: WendyE2ESession) async throws -> String {
        try Self.verifyScope(descriptor)
        let result = try await cli.run(
            executable: "/usr/bin/sha256sum",
            arguments: [source.path],
            timeoutSeconds: 20,
            recording: .privateCommand
        )
        try AuthModesDirectCLI.requirePublic(Data(result.stdout.utf8), Data(result.stderr.utf8))
        guard !result.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
        try result.requireSuccess()
        try #require(result.stderr.isEmpty)
        let digest = try #require(result.stdout.split(whereSeparator: \.isWhitespace).first)
        try #require(digest.count == 64)
        let isHex = digest.allSatisfy { $0.isHexDigit }
        try #require(isHex)
        return String(digest)
    }

    func cleanup() throws {
        try Self.verifyScope(descriptor)
        if FileManager.default.fileExists(atPath: source.path) {
            guard written.contains(try Data(contentsOf: source)) else { throw Failure.changedSeed }
            try FileManager.default.removeItem(at: source)
        }
        guard try FileManager.default.contentsOfDirectory(atPath: partition.path).isEmpty else {
            throw Failure.unexpectedPartitionContent
        }
        let receipt: [String: Any] = [
            "scope": "private mount-only /config tmpfs; no USB installation",
            "outerMountNamespace": descriptor.outerMountNamespace,
            "innerMountNamespace": descriptor.innerMountNamespace,
            "partitionEmpty": true, "exactOwnedSeedCleanup": true,
        ]
        try JSONSerialization.data(withJSONObject: receipt, options: [.sortedKeys]).write(
            to: artifacts.appendingPathComponent("auth-modes-seed-cleanup.json")
        )
    }
}
