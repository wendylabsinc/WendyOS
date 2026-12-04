#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct NativeTutorialImageTests {
        enum Change: String, CaseIterable {
            case original, duplicatePlatform, stateManifest, position, stateDigest, secondPayload,
                payload, owner, mode, diffID, compressedSize, manifestHash, missingState
        }

        @Test func runtimeConfigurationRetainsAllFieldsAndOnlyRemovesRecipeAddition() throws {
            let health: [String: Any] = [
                "Test": [
                    "CMD", "python", "-c",
                    "import urllib.request; urllib.request.urlopen('http://localhost:8000/health')",
                ],
                "Interval": 30_000_000_000, "Timeout": 3_000_000_000, "StartPeriod": 5_000_000_000,
                "Retries": 3,
            ]
            let env = ["PATH=/bin", "PYTHONUNBUFFERED=1"]
            let base: [String: Any] = [
                "User": "65532", "WorkingDir": "/app", "Cmd": ["python", "app.py"], "Env": env,
                "Healthcheck": health, "UnknownField": true,
            ]
            func image(
                _ changes: [String: Any] = [:],
                remove: String? = nil
            ) throws -> NativeTutorialImage.Configuration {
                var fields = base.merging(changes) { _, value in value }
                if let remove { fields.removeValue(forKey: remove) }
                return try .init(
                    JSONSerialization.data(withJSONObject: [
                        "config": fields, "rootfs": ["diff_ids": ["base", "app"]],
                    ])
                )
            }
            let original = try image().comparable(recipeEdit: false)
            #expect(try image().declaredHealthcheck())
            #expect(try !image(remove: "Healthcheck").declaredHealthcheck())
            #expect(try original != image(remove: "Healthcheck").comparable(recipeEdit: false))
            #expect(try original != image(["UnknownField": 1]).comparable(recipeEdit: false))
            #expect(
                try original != image(["Env": Array(env.reversed())]).comparable(recipeEdit: false)
            )
            #expect(
                try original
                    == image(["Env": env + ["LESSON_REVISION=2"]]).comparable(recipeEdit: true)
            )
            for bad in [
                env, env + ["LESSON_REVISION=1"], env + ["LESSON_REVISION=2", "LESSON_REVISION=2"],
                ["LESSON_REVISION=2"],
            ] {
                #expect(throws: AppTerminalError.self) {
                    try image(["Env": bad]).comparable(recipeEdit: true)
                }
            }
        }

        @Test func manifestAndConfigKeepOriginalProcessBytes() async throws {
            let fm = FileManager.default
            let root = fm.temporaryDirectory.appendingPathComponent(
                "tutorial-json-" + UUID().uuidString
            )
            try fm.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { do { try fm.removeItem(at: root) } catch { Issue.record(error) } }
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path,
                env: ["HOME": root.path]
            )
            do {
                for manifest in [true, false] {
                    let object: [String: Any]
                    if manifest {
                        object = [
                            "config": [
                                "digest": "sha256:" + String(repeating: "0", count: 64), "size": 8,
                            ], "layers": [], "comment": "�",
                        ]
                    } else {
                        object = ["rootfs": ["diff_ids": ["one"]], "config": ["Comment": "�"]]
                    }
                    let valid = try JSONSerialization.data(
                        withJSONObject: object,
                        options: .sortedKeys
                    )
                    var malformed = valid
                    malformed.replaceSubrange(
                        try #require(valid.range(of: Data("�".utf8))),
                        with: [0xff]
                    )
                    let extraComma = valid.dropLast() + Data(",}".utf8)
                    for (data, accepted) in [
                        (valid, true), (malformed, false), (extraComma, false),
                    ] {
                        let source = root.appendingPathComponent(UUID().uuidString)
                        try data.write(to: source, options: .withoutOverwriting)
                        let bytes = try await NativeTutorialDeployment.contentBytes(
                            cli,
                            command: ["/bin/cat", source.path],
                            at: root.appendingPathComponent(UUID().uuidString)
                        )
                        try #require(bytes == data)
                        func decode() throws {
                            if manifest {
                                _ = try NativeTutorialImage.manifest(bytes)
                            } else {
                                let config = try NativeTutorialImage.Configuration(bytes)
                                try NativeTutorialImage.require(
                                    config.fields["Comment"] as? String == "�",
                                    "Literal Unicode replacement character changed"
                                )
                            }
                        }
                        if accepted {
                            try decode()
                        } else {
                            #expect(throws: AppTerminalError.self) { try decode() }
                        }
                    }
                }
            } catch {
                try await cli.end()
                throw error
            }
            try await cli.end()
        }

        @Test(arguments: Change.allCases)
        func tutorialGraph(_ change: Change) async throws {
            let fm = FileManager.default
            let root = fm.temporaryDirectory.appendingPathComponent(
                "tutorial-image-" + UUID().uuidString
            )
            try fm.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { do { try fm.removeItem(at: root) } catch { Issue.record(error) } }
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path,
                env: ["HOME": root.path]
            )
            do { try await exercise(change, root: root, cli: cli) } catch {
                try await cli.end()
                throw error
            }
            try await cli.end()
        }

        private func exercise(_ change: Change, root: URL, cli: WendyE2ESession) async throws {
            let fm = FileManager.default
            let repo = CLIAndAgentScenario.repositoryRootDirectoryURL()
            let source = try Data(
                contentsOf: repo.appendingPathComponent("Examples/StagefileGettingStarted/app.py")
            )
            let file = root.appendingPathComponent("app/app.py")
            try fm.createDirectory(
                at: file.deletingLastPathComponent(),
                withIntermediateDirectories: false
            )
            try (change == .payload ? Data("altered".utf8) : source).write(to: file)
            try fm.setAttributes(
                [.posixPermissions: change == .mode ? 0o600 : 0o644],
                ofItemAtPath: file.path
            )
            if change == .secondPayload {
                try source.write(to: root.appendingPathComponent("app/second.py"))
            }
            let uid = change == .owner ? 2 : 0
            let owner =
                cli.machine.os == .linux ? "--owner=\(uid) --group=0" : "--uid \(uid) --gid 0"
            try await cli.sh(
                "LC_ALL=C tar " + owner + " -cf raw.tar app && gzip -c raw.tar > compressed.gz"
            ) { try $0.requireSuccess() }
            let raw = try Data(contentsOf: root.appendingPathComponent("raw.tar"))
            let layer = try Data(contentsOf: root.appendingPathComponent("compressed.gz"))
            let blobs = root.appendingPathComponent("blobs/sha256")
            try fm.createDirectory(at: blobs, withIntermediateDirectories: true)
            func json(_ data: Any) throws -> Data {
                try JSONSerialization.data(withJSONObject: data, options: .sortedKeys)
            }
            func add(_ data: Data) throws -> [String: Any] {
                let digest = try NativeTutorialImage.digest(data)
                try data.write(to: blobs.appendingPathComponent(String(digest.dropFirst(7))))
                return ["digest": digest, "size": data.count]
            }
            let other = "sha256:" + String(repeating: "1", count: 64)
            let diffID = change == .diffID ? other : try NativeTutorialImage.digest(raw)
            let health: [String: Any] = [
                "Test": [
                    "CMD", "python", "-c",
                    "import urllib.request; urllib.request.urlopen('http://localhost:8000/health')",
                ],
                "Interval": 30_000_000_000, "Timeout": 3_000_000_000, "StartPeriod": 5_000_000_000,
                "Retries": 3,
            ]
            let config = try add(
                json([
                    "rootfs": ["diff_ids": [other, diffID]],
                    "config": [
                        "User": "65532", "WorkingDir": "/app", "Cmd": ["python", "app.py"],
                        "Healthcheck": health, "Env": ["PYTHONUNBUFFERED=1"],
                    ],
                ])
            )
            var app = try add(layer)
            if change == .compressedSize { app["size"] = layer.count + 1 }
            let manifest = try add(
                json(["config": config, "layers": [["digest": other, "size": 10], app]])
            )
            let manifestDigest = try #require(manifest["digest"] as? String)
            let appDigest = try #require(app["digest"] as? String)
            var row = manifest
            row["platform"] = ["os": "linux", "architecture": "arm64"]
            try json(["manifests": change == .duplicatePlatform ? [row, row] : [row]]).write(
                to: root.appendingPathComponent("index.json")
            )
            if change != .missingState {
                try json([
                    "deps_hash": other,
                    "manifest_digest": change == .stateManifest ? other : manifestDigest,
                    "app_layer_positions": [change == .position ? 0 : 1],
                    "app_layer_digests": [change == .stateDigest ? other : appDigest],
                ]).write(to: root.appendingPathComponent("state.json"))
            }
            if change == .manifestHash {
                let path = blobs.appendingPathComponent(String(manifestDigest.dropFirst(7)))
                let count = try Data(contentsOf: path).count
                try Data(repeating: 0, count: count).write(to: path)
            }
            func observe() async throws {
                let actual = try AppsFixtureFiles.withDirectory(cli, path: root.path) {
                    try NativeTutorialImage.cached($0)
                }
                try await NativeTutorialArchive.verify(
                    actual.appBytes,
                    compressed: true,
                    diffID: try #require(actual.diffIDs.last),
                    source: source,
                    mode: 0o644,
                    cli: cli,
                    scratch: root
                )
            }
            if change == .original {
                try await observe()
            } else {
                await #expect(throws: (any Error).self) { try await observe() }
            }
        }
    }
#endif
