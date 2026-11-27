import Foundation
import Testing
import WendyE2ETesting

extension HTTPAppFixture {
    struct UnverifiedVolume: Error, CustomStringConvertible {
        let description: String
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

    func cleanVolume(
        _ cli: WendyE2ESession,
        name: String,
        initialApps: [App],
        initialVolumes: [Volume],
        ownershipError: UnverifiedVolume?
    ) async throws {
        let remaining = try await volumes(cli)
        let matches = remaining.filter { $0.name == name }
        if !matches.isEmpty {
            if let ownershipError { throw ownershipError }
            let apps = try await inventory(cli)
            try #require(
                apps.sorted { $0.name < $1.name } == initialApps.sorted { $0.name < $1.name }
            )
            try #require(
                matches.count == 1 && matches[0].usedBy.isEmpty,
                "Residual volume has ambiguous ownership: \(name)"
            )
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
        filePath: String = #filePath,
        function: String = #function,
        line: Int = #line,
        _ body:
            @Sendable (
                HTTPAppFixture, WendyE2ESession, WendyE2ESession, CloudReferenceFixture.Target
            ) async throws -> Void
    ) async throws {
        let target = try CloudReferenceFixture.target()
        let address = try requireLANDevice(WendyE2EEnvironment.deviceAddress)
        try await scenario().runWithCloudObserver(
            filePath: filePath,
            function: function,
            line: line
        ) { cli, observer in
            try await CloudReferenceFixture.prepare(observer, target: target)
            try await CloudReferenceFixture.requireLANBinding(
                observer,
                address: address,
                target: target
            )
            let roster = try await CloudReferenceFixture.roster(
                observer,
                target: target,
                all: false
            )
            try CloudReferenceFixture.selected(roster, target: target)
            try await withProject(
                cli: cli,
                imageMayBeImported: false,
                mode: .prebuiltCompose,
                persistedData: true
            ) { fixture in
                try await fixture.deploy(cli)
                try await body(fixture, cli, observer, target)
            }
            try await CloudReferenceFixture.preserved(observer)
        }
    }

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
        writing value: String? = nil
    ) async throws -> Data? {
        try #require(process.app == app && UUID(uuidString: process.instance) != nil)
        // Only internally generated UUIDs may enter the shell arguments.
        var put = ""
        if let value {
            try #require(UUID(uuidString: value)?.uuidString == value)
            put = "-X PUT -H 'If-Match: \(process.instance)' --data-binary '\(value)'"
        }
        let result = try await cli.sh(
            "curl --noproxy '*' --fail --silent --show-error --max-time 4 \(put) 'http://\(device):\(port)/record'"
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

    func writeFreshRecord(_ cli: WendyE2ESession, process: Response) async throws -> Data {
        try #require(process.version == "1.0.0")
        let prior = try await record(cli, process: process)
        guard prior == nil else {
            throw UnverifiedVolume(description: "Fresh mount for \(app) already contains a record")
        }
        let value = UUID().uuidString
        let bytes = Data(value.utf8)
        let written = try await record(cli, process: process, writing: value)
        try #require(written == bytes)
        try await requireRecord(cli, process: process, bytes: bytes)
        return bytes
    }

    func requireRecord(_ cli: WendyE2ESession, process: Response, bytes: Data) async throws {
        let stored = try await record(cli, process: process)
        try #require(stored == bytes)
    }
}
