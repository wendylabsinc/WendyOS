#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    import WendyE2EWorkspace

    @Suite struct HTTPAppVersionControlTests {
        @Test(
            .enabled(
                if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .current
                    && WendyE2EEnvironment.cliBinDirectory != nil
                    && WendyE2EEnvironment.isolation == .perTest
            )
        )
        func editsTheInitializedManifestOnlyAfterItHasAnEnvironment() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let app = try HTTPAppFixture(device: "fixture.local", mode: .sourceBuild)
                try await cli.sh(
                    "mkdir \(app.app) && cd \(app.app) && wendy init --app-id \(app.app) --target wendyos --language python --no-extra-entitlements --assistant skip --git-init no"
                )
                let path = app.app + "/wendy.json"
                let initial = try AppsFixtureFiles.withRoot(cli) { try $0.read(path) }
                var config = try #require(
                    JSONSerialization.jsonObject(with: initial) as? [String: Any]
                )
                try #require(config["appId"] as? String == app.app && config["env"] == nil)
                await #expect(throws: AppTerminalError.self) {
                    try await app.setVersion(cli, "2.0.0")
                }
                #expect(try AppsFixtureFiles.withRoot(cli) { try $0.read(path) } == initial)
                config["env"] = ["E2E_HTTP_PORT": String(app.port)]
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.overwrite(JSONSerialization.data(withJSONObject: config), to: path)
                }
                try await app.setVersion(cli, "2.0.0")
                config["version"] = "2.0.0"
                config["env"] = ["E2E_HTTP_PORT": String(app.port), "E2E_HTTP_VERSION": "2.0.0"]
                let actual = try AppsFixtureFiles.withRoot(cli) { try $0.read(path) }
                #expect(
                    try JSONSerialization.data(
                        withJSONObject: JSONSerialization.jsonObject(with: actual),
                        options: [.sortedKeys]
                    ) == JSONSerialization.data(withJSONObject: config, options: [.sortedKeys])
                )
            }
        }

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
            for machine in [
                WendyE2EMachine(id: "other", name: "Other host", address: "fixture.invalid"),
                WendyE2EMachine(id: "windows", name: "Windows CLI", os: .windows, isLocal: true),
            ] {
                let unsupported = try await WendyE2ESession.begin(
                    for: machine,
                    workingDirectory: root.path
                )
                await #expect(throws: AppsFixtureFiles.Failure.self) {
                    try await app.setVersion(unsupported, "wrong host")
                }
                for expectation in [HTTPAppFixture.TCPExpectation.ready, .unused] {
                    await #expect(throws: AppsFixtureFiles.Failure.self) {
                        try await app.checkTCP(unsupported, expectation)
                    }
                }
                #expect(try Data(contentsOf: manifest) == old)
                try await unsupported.end()
            }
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

        @Test func stagedRemoteProbePathDoesNotBypassUnsupportedTransport() async throws {
            let remote = WendyE2EMachine(
                id: "staged-cli",
                name: "Staged CLI",
                os: .linux,
                tags: [.cli],
                user: "fixture",
                address: "fixture.invalid"
            )
            let session = try await WendyE2ESession.begin(for: remote)
            #expect(
                try HTTPAppFixture.tcpProbePath(
                    session,
                    stagedBinDirectory: "/private/staged tools"
                ) == "/private/staged tools/swift-e2e-testing"
            )
            await #expect(throws: AppsFixtureFiles.Failure.unsupportedSession) {
                try await HTTPAppFixture.checkTCP(
                    session,
                    .ready,
                    host: "127.0.0.1",
                    port: 49_382
                )
            }
            try await session.end()
        }
    }
#endif
