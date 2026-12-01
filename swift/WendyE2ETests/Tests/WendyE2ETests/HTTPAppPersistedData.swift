import Foundation
import Testing
import WendyE2ETesting

extension HTTPAppFixture {
    struct UnverifiedVolume: Error, CustomStringConvertible {
        let description: String
    }

    actor VolumeCleanup {
        let name: String
        private var ownedBytes: Int64 = 0
        private var ambiguity: String?

        init(name: String) { self.name = name }

        func retain(_ reason: String) {
            ambiguity = ambiguity ?? reason
        }

        func confirmFreshWrite(_ count: Int) {
            ownedBytes += Int64(count)
        }

        func confirmedRemoval() { ownedBytes = 0 }

        func checkInventory(_ rows: [Volume], owner: String, route: String, minimumSize: Int) {
            let matches = rows.filter { $0.name == name }
            guard matches.count == 1, matches[0].usedBy == [owner] else {
                let reason =
                    "\(route) expected owner \(owner) for \(name), observed \(matches.map(\.usedBy))"
                retain(reason)
                Issue.record("\(reason)")
                return
            }
            #expect(matches[0].sizeBytes >= Int64(minimumSize))
        }

        func requireOwnedContents(size: Int64) throws {
            if let ambiguity { throw UnverifiedVolume(description: ambiguity) }
            guard size == ownedBytes else {
                throw UnverifiedVolume(
                    description:
                        "Residual \(name) contains \(size) bytes, but the fixture confirmed \(ownedBytes)"
                )
            }
        }
    }

    /// The scenario's after hook removes the outer private volume after every app scope has unwound.
    actor DeferredVolumeCleanup {
        private var cleanup: (@Sendable (WendyE2ESession) async throws -> Void)?

        func register(_ action: @escaping @Sendable (WendyE2ESession) async throws -> Void) throws {
            try #require(cleanup == nil)
            cleanup = action
        }

        func run(_ cli: WendyE2ESession) async throws {
            try await cleanup?(cli)
        }
    }

    struct Volume: Decodable, Sendable {
        let name: String
        let path: String
        let sizeBytes: Int64
        let usedBy: [String]
        enum CodingKeys: String, CodingKey { case name, path, sizeBytes, usedBy }

        init(from decoder: any Decoder) throws {
            let fields = try decoder.container(keyedBy: CodingKeys.self)
            name = try fields.decode(String.self, forKey: .name)
            path = try fields.decode(String.self, forKey: .path)
            sizeBytes = try fields.decode(Int64.self, forKey: .sizeBytes)
            // The CLI emits null for an unowned volume. A missing field is ambiguous.
            usedBy = try fields.decode([String]?.self, forKey: .usedBy) ?? []
        }
    }

    func volumes(_ cli: WendyE2ESession) async throws -> [Volume] {
        let result = try await cli.sh("\(command) device volumes list") { result in
            try result.requireSuccess()
            return result
        }
        return try JSONDecoder().decode([Volume].self, from: Data(result.stdout.utf8))
    }

    func requireVolumeOwners(_ cli: WendyE2ESession, owners: [String]) async throws {
        let volume = try #require(volume)
        do {
            let rows = try await volumes(cli).filter { $0.name == volume.name }
            try #require(rows.count == 1 && rows[0].usedBy.sorted() == owners.sorted())
            try await volume.requireOwnedContents(size: rows[0].sizeBytes)
        } catch {
            await volume.retain("Volume ownership or contents unverified: \(error)")
            throw error
        }
    }

    func requireRestoredApps(_ cli: WendyE2ESession, _ baseline: [App]) async throws {
        let apps = try await inventory(cli)
        try #require(apps.sorted { $0.name < $1.name } == baseline.sorted { $0.name < $1.name })
    }

    func cleanVolume(
        _ cli: WendyE2ESession,
        volume: VolumeCleanup,
        initialApps: [App],
        initialVolumes: [Volume]
    ) async throws {
        let name = volume.name
        let remaining = try await volumes(cli)
        let matches = remaining.filter { $0.name == name }
        if !matches.isEmpty {
            try await requireRestoredApps(cli, initialApps)
            try #require(
                matches.count == 1 && matches[0].usedBy.isEmpty,
                "Residual volume has ambiguous ownership: \(name)"
            )
            try await volume.requireOwnedContents(size: matches[0].sizeBytes)
            try await cli.sh("\(command) device volumes remove '\(name)' --force")
        }
        // Other apps may write to their own data while the test runs.
        let restored = matches.isEmpty ? remaining : try await volumes(cli)
        try #require(
            restored.count == initialVolumes.count && !restored.contains { $0.name == name }
        )
        for prior in initialVolumes {
            let rows = restored.filter { $0.name == prior.name }
            try #require(
                rows.count == 1 && rows[0].path == prior.path
                    && rows[0].usedBy.sorted() == prior.usedBy.sorted()
            )
        }
    }

    static func withPersistedApp(
        brokerOnly: Bool = false,
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line,
        _ body:
            @Sendable (
                HTTPAppFixture, WendyE2ESession, WendyE2ESession, CloudReferenceFixture.Target
            ) async throws -> Void
    ) async throws {
        let target = try CloudReferenceFixture.target()
        try await scenario().runWithCloudObserver(
            filePath: filePath,
            function: function,
            line: line
        ) { cli, observer in
            try await CloudReferenceFixture.prepareLANObserver(
                observer,
                target: target,
                brokerOnly: brokerOnly
            )
            try await withPersistedDeployment(cli) { fixture in
                try await body(fixture, cli, observer, target)
            }
            try await CloudReferenceFixture.preserved(observer)
        }
    }

    static func withPersistedDeployment(
        _ cli: WendyE2ESession,
        deferredCleanup: DeferredVolumeCleanup? = nil,
        _ body: @Sendable (HTTPAppFixture) async throws -> Void
    ) async throws {
        try await withProject(
            cli: cli,
            imageMayBeImported: false,
            mode: .prebuiltCompose,
            persistedData: true,
            deferredCleanup: deferredCleanup
        ) { fixture in
            try await fixture.deploy(cli)
            try await body(fixture)
        }
    }

    enum RecordSlot: String { case record, reply }

    private struct Record: Decodable {
        let app: String
        let instance: String
        let version: String
        let present: Bool
        let bytes: Data?
    }

    private func record(
        _ cli: WendyE2ESession,
        process: Response,
        slot: RecordSlot,
        writing value: String? = nil
    ) async throws -> Data? {
        try #require(process.app == app && UUID(uuidString: process.instance) != nil)
        // Only internally generated UUIDs may enter the shell arguments.
        var put = ""
        if let value {
            try #require(UUID(uuidString: value)?.uuidString == value)
            put = "-X PUT -H 'If-Match: \(process.instance)' --data-binary '\(value)'"
        }
        let prefix = mountPath == "/mnt/shared" ? "/shared" : ""
        let result = try await cli.sh(
            "curl --noproxy '*' --fail --silent --show-error --max-time 4 \(put) 'http://\(httpHost):\(port)\(prefix)/\(slot.rawValue)'"
        ) { result in
            try result.requireSuccess()
            return result
        }
        let record = try JSONDecoder().decode(Record.self, from: Data(result.stdout.utf8))
        try #require(
            record.app == app && record.instance == process.instance
                && record.version == process.version
        )
        try #require(record.present == (record.bytes != nil))
        return record.bytes
    }

    func writeFreshRecord(
        _ cli: WendyE2ESession,
        process: Response,
        slot: RecordSlot = .record
    ) async throws -> Data {
        try #require(process.version == "1.0.0")
        let volume = try #require(volume)
        do {
            try await requireRecord(cli, process: process, bytes: nil, slot: slot)
            let value = UUID().uuidString
            let bytes = Data(value.utf8)
            let written = try await record(cli, process: process, slot: slot, writing: value)
            try #require(written == bytes)
            try await requireRecord(cli, process: process, bytes: bytes, slot: slot)
            await volume.confirmFreshWrite(bytes.count)
            return bytes
        } catch {
            await volume.retain("Fresh record and fixture write unverified: \(error)")
            throw error
        }
    }

    func requireRecord(
        _ cli: WendyE2ESession,
        process: Response,
        bytes: Data?,
        slot: RecordSlot = .record
    ) async throws {
        do {
            let stored = try await record(cli, process: process, slot: slot)
            try #require(stored == bytes)
        } catch {
            await volume?.retain("Stored record unverified: \(error)")
            throw error
        }
    }
}
