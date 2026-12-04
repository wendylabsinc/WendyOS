#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct HTTPAppVersionControlTests {
        @Test func changesOnlyTheTwoVersionValuesInTheOwnedProject() async throws {
            let fm = FileManager.default
            let root = fm.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try fm.createDirectory(at: root, withIntermediateDirectories: false)
            defer {
                do { try fm.removeItem(at: root) } catch { Issue.record(error) }
            }
            let app = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector,
                mode: .prebuiltCompose,
                managedPort: 13000
            )
            let project = root.appendingPathComponent(app.app)
            try fm.createDirectory(at: project, withIntermediateDirectories: false)
            let manifest = project.appendingPathComponent("wendy.json")
            let peer = root.appendingPathComponent("other.json")
            let old = Data(
                #"{"env":{"E2E_HTTP_PORT":"13000","other":false},"version":"1","list":[null,4,true,"é"]}"#
                    .utf8
            )
            try old.write(to: manifest)
            try old.write(to: peer)
            try fm.setAttributes([.posixPermissions: 0o640], ofItemAtPath: manifest.path)
            let cli = try await WendyE2ESession.begin(for: .current, workingDirectory: root.path)
            try await app.setVersion(cli, "2.0.0")
            let expected = Data(
                #"{"env":{"E2E_HTTP_PORT":"13000","E2E_HTTP_VERSION":"2.0.0","other":false},"version":"2.0.0","list":[null,4,true,"é"]}"#
                    .utf8
            )
            func canonical(_ bytes: Data) throws -> Data {
                try JSONSerialization.data(
                    withJSONObject: JSONSerialization.jsonObject(with: bytes),
                    options: [.sortedKeys]
                )
            }
            #expect(try canonical(Data(contentsOf: manifest)) == canonical(expected))
            #expect(
                try fm.attributesOfItem(atPath: manifest.path)[.posixPermissions] as? Int == 0o640
            )
            for invalid in ["{", "{}", #"{"env":[],"version":"1"}"#] {
                let bytes = Data(invalid.utf8)
                try bytes.write(to: manifest)
                await #expect(throws: (any Error).self) { try await app.setVersion(cli, "bad") }
                #expect(try Data(contentsOf: manifest) == bytes)
            }
            try fm.removeItem(at: manifest)
            try fm.createSymbolicLink(at: manifest, withDestinationURL: peer)
            await #expect(throws: AppsFixtureFiles.Failure.self) {
                try await app.setVersion(cli, "bad")
            }
            #expect(try Data(contentsOf: peer) == old)
            try await cli.end()
        }
    }
#endif
