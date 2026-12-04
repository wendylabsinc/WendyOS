import Foundation
import Testing
import WendyE2ETesting

/// Local filesystem boundary controls; these do not prove a device or Cloud lifecycle.
@Suite(.enabled(if: authModesLocalTestsSupported, "Requires the local POSIX journal host"))
struct AuthModesJournalBoundaryTests {
    private func withFixture(
        _ body: (AuthModesLiveFixture, URL) async throws -> Void
    ) async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(
            "auth-modes-journal-" + UUID().uuidString
        )
        try FileManager.default.createDirectory(
            at: root,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        defer {
            do { try FileManager.default.removeItem(at: root) } catch {
                Issue.record(error, "Private journal control cleanup failed")
            }
        }
        let fixture = AuthModesLiveFixture(
            device: "127.0.0.1:50051",
            resource: "local-journal-control",
            holder: "local control",
            recoveryDirectory: root.path,
            cloudGRPC: nil,
            tenant: nil,
            mdnsInstance: nil,
            disposableEnrollment: false
        )
        try await body(fixture, root)
    }

    private func object(_ fixture: AuthModesLiveFixture) -> [String: Any] {
        [
            "device": fixture.device, "resource": fixture.resource,
            "apps": ["old"], "name": "old-name",
            "future": [
                "values": [NSNull(), true, Int64(9_007_199_254_740_993)], "note": "journal φ",
            ],
            "binding": ["device": fixture.device, "resource": fixture.resource],
        ]
    }

    @Test
    func `local initialization and atomic app append preserve opaque fields and bindings`()
        async throws
    {
        try await withFixture { fixture, root in
            try await WendyE2ESession.with(.current) { cli in
                let initial = object(fixture)
                let source = root.appendingPathComponent("initial.json")
                try JSONSerialization.data(withJSONObject: initial).write(to: source)
                try await fixture.initializeJournal(cli)
                let journal = root.appendingPathComponent("journal.json")
                let initialMode =
                    try FileManager.default.attributesOfItem(atPath: journal.path)[
                        .posixPermissions
                    ] as? NSNumber
                #expect(initialMode?.intValue == 0o600)
                let initialized = try #require(
                    try AuthModesJSON.object(String(contentsOf: journal, encoding: .utf8))
                        as? [String: Any]
                )
                let name = try #require(initialized["name"] as? String)
                #expect(
                    name.range(of: "^auth-modes-[0-9a-f]{12}$", options: .regularExpression) != nil
                )
                var expected = initial
                expected["apps"] = [String]()
                expected["name"] = name
                let initializedFields = NSDictionary(dictionary: initialized).isEqual(to: expected)
                #expect(initializedFields)
                for _ in 0..<2 {
                    let before = try Data(contentsOf: journal)
                    let reader = try FileHandle(forReadingFrom: journal)
                    defer {
                        do { try reader.close() } catch {
                            Issue.record(error, "Journal reader close failed")
                        }
                    }
                    try await fixture.recordApp(cli, name: "e2e-boundary-app")
                    let oldSnapshot = try reader.readToEnd()
                    let atomicSnapshot = oldSnapshot == before
                    #expect(
                        atomicSnapshot,
                        "An open reader must retain the complete previous inode"
                    )
                    var apps = try #require(expected["apps"] as? [String])
                    apps.append("e2e-boundary-app")
                    expected["apps"] = apps
                    let actual = try #require(
                        try AuthModesJSON.object(String(contentsOf: journal, encoding: .utf8))
                            as? [String: Any]
                    )
                    let retainedFields = NSDictionary(dictionary: actual).isEqual(to: expected)
                    #expect(retainedFields)
                    let attributes = try FileManager.default.attributesOfItem(atPath: journal.path)
                    #expect((attributes[.posixPermissions] as? NSNumber)?.intValue == 0o600)
                }
                #expect(
                    !FileManager.default.fileExists(
                        atPath: root.appendingPathComponent("journal.next").path
                    )
                )
            }
        }
    }

    @Test
    func `missing malformed or mismatched journal inputs fail without replacement`() async throws {
        try await withFixture { fixture, root in
            try await WendyE2ESession.with(.current) { cli in
                let journal = root.appendingPathComponent("journal.json")
                await #expect(throws: (any Error).self) {
                    try await fixture.recordApp(cli, name: "e2e-boundary")
                }
                await #expect(throws: (any Error).self) { try await fixture.initializeJournal(cli) }
                #expect(!FileManager.default.fileExists(atPath: journal.path))
                let valid = object(fixture)
                var wrongDevice = valid
                wrongDevice["device"] = "other.local"
                var wrongResource = valid
                wrongResource["resource"] = "other-resource"
                var missingApps = valid
                missingApps.removeValue(forKey: "apps")
                var wrongApps = valid
                wrongApps["apps"] = "not an array"
                let malformed = [
                    Data("{\"device\":\"unfinished".utf8), Data("[{},]".utf8), Data("[]".utf8),
                ]
                let objects = try [wrongDevice, wrongResource, missingApps, wrongApps].map {
                    try JSONSerialization.data(withJSONObject: $0)
                }
                for data in malformed + objects {
                    try data.write(to: journal)
                    await #expect(throws: (any Error).self) {
                        try await fixture.recordApp(cli, name: "e2e-boundary")
                    }
                    let unchanged = try Data(contentsOf: journal) == data
                    #expect(unchanged)
                }
                let prior = try Data(contentsOf: journal)
                for data in malformed + objects.prefix(2) {
                    try data.write(to: root.appendingPathComponent("initial.json"))
                    await #expect(throws: (any Error).self) {
                        try await fixture.initializeJournal(cli)
                    }
                    let unchanged = try Data(contentsOf: journal) == prior
                    #expect(unchanged)
                }
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o755],
                    ofItemAtPath: root.path
                )
                await #expect(throws: AuthModesLiveFixture.JournalFailure.privateDirectoryRequired)
                {
                    try await fixture.recordApp(cli, name: "e2e-boundary")
                }
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o700],
                    ofItemAtPath: root.path
                )
            }
        }
    }

    @Test
    func `remote CLI sessions are rejected before touching local journal inputs`() async throws {
        try await withFixture { fixture, root in
            let remote = WendyE2EMachine(
                id: "journal-remote-control",
                name: "unused remote control",
                address: "unused.invalid"
            )
            try await WendyE2ESession.with(remote) { cli in
                await #expect(throws: AuthModesLiveFixture.JournalFailure.localCLIRequired) {
                    try await fixture.initializeJournal(cli)
                }
                await #expect(throws: AuthModesLiveFixture.JournalFailure.localCLIRequired) {
                    try await fixture.recordApp(cli, name: "e2e-boundary")
                }
            }
            #expect(try FileManager.default.contentsOfDirectory(atPath: root.path).isEmpty)
        }
    }
}
