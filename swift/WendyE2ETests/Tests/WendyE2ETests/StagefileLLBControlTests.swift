import Foundation
import Testing
import WendyE2ETesting

@Suite struct StagefileLLBControlTests {
    private func image(_ object: [String: Any]) throws -> DockerTargetContract.Image {
        try JSONDecoder().decode(
            DockerTargetContract.Image.self,
            from: JSONSerialization.data(withJSONObject: object)
        )
    }

    @Test func lockedImageAndExactSource() throws {
        let config: [String: Any] = [
            "User": "65532", "Entrypoint": ["python3", "main.py"], "Cmd": [],
        ]
        let document: [String: Any] = [
            "Id": "candidate", "Os": "linux", "Architecture": "arm64", "Config": config,
            "RootFS": ["Layers": ["base1", "base2", "app"]],
        ]
        let base = try image(
            document.merging(["RootFS": ["Layers": ["base1", "base2"]]]) { _, new in new }
        )
        let bytes = Data("print(1)\n".utf8)
        func check(_ changes: [String: Any] = [:], _ actual: Data = Data("print(1)\n".utf8)) throws
        {
            let item = try image(document.merging(changes) { _, new in new })
            try StagefileLLBFixture.requireImage(item, base: base, bytes: actual, source: bytes)
        }
        try check()
        for delta: [String: Any] in [
            ["Os": "darwin"], ["Architecture": "amd64"],
            ["RootFS": ["Layers": ["base2", "base1", "app"]]],
        ] {
            #expect(throws: AppTerminalError.self) { try check(delta) }
        }
        for delta: [String: Any] in [
            ["User": "0"], ["User": "root"], ["Entrypoint": ["python3"]], ["Cmd": ["false"]],
        ] {
            #expect(throws: AppTerminalError.self) {
                try check(["Config": config.merging(delta) { _, new in new }])
            }
        }
        for text in ["print(0)\n", "print(1)", "print(1)\r\n"] {
            #expect(throws: AppTerminalError.self) { try check([:], Data(text.utf8)) }
        }
    }

    @Test func detectsStaleResponsesAndForeignOwners() throws {
        let app = "e2e-llb-example"
        let name = app + "-first"
        let payload = [
            "service": "api", "wendy_app_id": app, "hostname": app, "ip": "127.0.0.1",
            "wendy_hostname": app, "note": "edited",
        ]
        try StagefileLLBFixture.requirePayload(payload, app: app, note: "edited")
        for key in payload.keys {
            #expect(throws: AppTerminalError.self) {
                try StagefileLLBFixture.requirePayload(
                    payload.merging([key: "wrong"]) { _, new in new },
                    app: app,
                    note: "edited"
                )
            }
        }
        func owner(_ containerName: String, _ labels: [String: String]) throws {
            let json: [String: Any] = [
                "Id": "container", "Name": containerName, "Image": "image",
                "Config": ["Labels": labels], "Path": "python3", "Args": [],
                "State": [
                    "Status": "running", "Running": true, "ExitCode": 0, "OOMKilled": false,
                    "Error": "", "FinishedAt": "",
                ], "RestartCount": 0,
            ]
            let c = try JSONDecoder().decode(
                DockerTargetContract.Container.self,
                from: JSONSerialization.data(withJSONObject: json)
            )
            try c.requireOwner(app: app, name: name, label: StagefileLLBFixture.label)
        }
        try owner("/" + name, [StagefileLLBFixture.label: app])
        #expect(throws: AppTerminalError.self) {
            try owner("/other", [StagefileLLBFixture.label: app])
        }
        #expect(throws: AppTerminalError.self) {
            try owner("/" + name, [StagefileLLBFixture.label: "foreign"])
        }
    }

    #if os(macOS) || os(Linux)
        @Test func realSourceAndLockSurvivePrivateEdit() async throws {
            let home = FileManager.default.temporaryDirectory.resolvingSymlinksInPath()
                .appendingPathComponent(UUID().uuidString)
            try FileManager.default.createDirectory(
                at: home,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? FileManager.default.removeItem(at: home) }
            let work = home.appendingPathComponent("work")
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: work.path,
                env: ["HOME": home.path]
            )
            try await cli.sh(":")
            let p = try DockerTargetProject(work: work, kind: .llb)
            try p.prepareDirectories()
            let example = StagefileLLBFixture.example
            let original = try Data(contentsOf: example.appendingPathComponent("main.py"))
            let inputs = try StagefileLLBFixture.populate(p, example: example)
            for name in StagefileLLBFixture.inputNames.prefix(2) {
                #expect(
                    try p.read(p.project.appendingPathComponent(name)).contents
                        == Data(contentsOf: example.appendingPathComponent(name))
                )
            }
            try StagefileLLBFixture.requireInputs(p, inputs: inputs, source: original)
            let path = p.project.appendingPathComponent("main.py")
            let edited = try StagefileLLBFixture.revised(original, app: p.app)
            try AppsFixtureFiles.withDirectory(cli, path: p.project.path) {
                try $0.overwrite(edited, to: "main.py")
            }
            try StagefileLLBFixture.requireInputs(p, inputs: inputs, source: edited)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o600],
                ofItemAtPath: path.path
            )
            #expect(throws: AppTerminalError.self) {
                try StagefileLLBFixture.requireInputs(p, inputs: inputs, source: edited)
            }
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o644],
                ofItemAtPath: path.path
            )
            let lock = p.project.appendingPathComponent("build.stagefile.lock.yaml")
            try Data("changed".utf8).write(to: lock)
            #expect(throws: AppTerminalError.self) {
                try StagefileLLBFixture.requireInputs(p, inputs: inputs, source: edited)
            }
            #expect(try Data(contentsOf: example.appendingPathComponent("main.py")) == original)
            try p.remove()
            let outside = home.appendingPathComponent("keep")
            try original.write(to: outside)
            try FileManager.default.createSymbolicLink(
                at: work.appendingPathComponent("llb-state.json"),
                withDestinationURL: outside
            )
            #expect(throws: AppTerminalError.self) {
                try StagefileLLBFixture.requireNoLegacyState(work)
            }
            await #expect(throws: AppTerminalError.self) {
                try await StagefileLLBFixture().cleanup(cli)
            }
            #expect(try Data(contentsOf: outside) == original)
            try await cli.end()
        }
    #endif
}
