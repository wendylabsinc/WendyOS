import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct ResourceFixtureProjectTests {
    @Test
    func `prepares the copied app and records the pinned target`() throws {
        let fixture = try Fixture()
        defer { try? FileManager.default.removeItem(at: fixture.root) }
        try fixture.project.prepare(addresses: fixture.addresses)

        let manifest = try Data(
            contentsOf: fixture.project.project.appendingPathComponent("wendy.json")
        )
        let object = try #require(JSONSerialization.jsonObject(with: manifest) as? [String: Any])
        #expect(object["appId"] as? String == fixture.app)
        #expect(object["value"] as? Int == 7)

        let receipt = try Data(
            contentsOf: fixture.project.directory.appendingPathComponent("owner.json")
        )
        let root = try #require(JSONSerialization.jsonObject(with: receipt) as? [String: Any])
        #expect(root["token"] as? String == fixture.owner)
        let target = try #require(root["target"] as? [Any])
        #expect(target.count == 5)
        #expect(target[0] as? String == fixture.app)
        #expect(target[1] as? String == "python-resources")
        #expect(target[2] as? String == fixture.device)
        #expect(target[3] as? Bool == false)
        #expect(target[4] as? [String] == fixture.addresses)
        #expect(try fixture.project.authorize(addresses: fixture.addresses))
    }

    @Test
    func `a different owner cannot authorize the project`() throws {
        let fixture = try Fixture()
        defer { try? FileManager.default.removeItem(at: fixture.root) }
        try fixture.project.prepare(addresses: fixture.addresses)
        let otherOwner = try fixture.makeProject(
            action: "authorize",
            owner: String(repeating: "b", count: 32)
        )

        #expect(try !otherOwner.authorize(addresses: fixture.addresses))
        #expect(FileManager.default.fileExists(atPath: fixture.project.directory.path))
    }

    @Test
    func `release removes only the owned project`() throws {
        let fixture = try Fixture()
        defer { try? FileManager.default.removeItem(at: fixture.root) }
        try fixture.project.prepare(addresses: fixture.addresses)
        let release = try fixture.makeProject(action: "release")

        try release.release(addresses: fixture.addresses)

        #expect(!FileManager.default.fileExists(atPath: fixture.project.directory.path))
        #expect(FileManager.default.fileExists(atPath: fixture.sourceManifest.path))
    }

    #if !os(Windows)
        @Test
        func `release refuses a symlink without touching its destination`() throws {
            let fixture = try Fixture()
            defer { try? FileManager.default.removeItem(at: fixture.root) }
            try fixture.project.prepare(addresses: fixture.addresses)
            let outside = fixture.root.appendingPathComponent("outside", isDirectory: true)
            try FileManager.default.createDirectory(at: outside, withIntermediateDirectories: false)
            let marker = outside.appendingPathComponent("marker")
            try Data("keep".utf8).write(to: marker)
            try FileManager.default.removeItem(at: fixture.project.directory)
            try FileManager.default.createSymbolicLink(
                at: fixture.project.directory,
                withDestinationURL: outside
            )

            let release = try fixture.makeProject(action: "release")
            #expect(throws: (any Error).self) {
                try release.release(addresses: fixture.addresses)
            }
            #expect(try Data(contentsOf: marker) == Data("keep".utf8))
        }
    #endif
}

private struct Fixture {
    let root: URL
    let repository: URL
    let app: String
    let owner = String(repeating: "a", count: 32)
    let device = "192.0.2.44:50051"
    let addresses = ["192.0.2.44"]
    let project: ResourceFixtureProject
    let sourceManifest: URL

    init() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent(
                "resource-fixture-project-" + UUID().uuidString,
                isDirectory: true
            )
        repository = root.appendingPathComponent("repository", isDirectory: true)
        app = "e2e-res-" + UUID().uuidString.lowercased()
        let source = repository.appendingPathComponent(
            ".github/ci-tests/python-resources",
            isDirectory: true
        )
        try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
        sourceManifest = source.appendingPathComponent("wendy.json")
        try Data("{\"appId\":\"sh.wendy.ci.python-resources\",\"value\":7}\n".utf8)
            .write(to: sourceManifest)
        project = try ResourceFixtureProject(
            action: "prepare",
            fixture: "python-resources",
            app: app,
            device: device,
            owner: owner,
            repository: repository.path,
            workingDirectory: root.path
        )
    }

    func makeProject(action: String, owner: String? = nil) throws -> ResourceFixtureProject {
        try ResourceFixtureProject(
            action: action,
            fixture: "python-resources",
            app: app,
            device: device,
            owner: owner ?? self.owner,
            repository: repository.path,
            workingDirectory: root.path
        )
    }
}
