import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsOCIFixtureTests {
    private enum ControlFailure: Error, Equatable { case invalidFixture, intendedBody }

    /// Share the actual ARM64 sample/tar/OCI control, including its independent
    /// system checksum and scoped cleanup, with raw RPC evidence consumers.
    static func withRealManifest(
        _ cli: WendyE2ESession,
        _ body: @Sendable (Data, String) async throws -> Void
    ) async throws {
        let layout = try await makeLayout(cli)
        var primaryError: (any Error)?
        do {
            let image = try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            let bytes = try AppsFixtureFiles.withCacheRoot(cli) {
                try $0.read(layout.root + "/blobs/sha256/" + image.digest.dropFirst(7))
            }
            try #require(image.digest == layout.digest)
            try await body(bytes, layout.digest)
        } catch { primaryError = error }
        do { try await clean(cli, layout: layout) } catch {
            Issue.record("Real OCI control cleanup failed")
            primaryError = primaryError ?? error
        }
        if let primaryError { throw primaryError }
    }

    /** Real ARM64 ELF and tar bytes form an OCI graph; system hashes independently supply expectations. */
    @Test
    func `verifies real ARM64 sample bytes through nested indexes and streaming layers`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let layout = try await Self.makeLayout(cli, nested: true)
            let image = try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            #expect(image.digest == layout.digest)
            #expect(image.layers == [.init(digest: layout.layer, size: layout.layerSize)])
            var chunks = 0
            var maximum = 0
            try AppsFixtureFiles.withCacheRoot(cli) { files in
                let count = try files.chunks(
                    layout.root + "/blobs/sha256/" + layout.layer.dropFirst(7),
                    limit: 64 * 1_048_576
                ) { data in
                    chunks += 1
                    maximum = max(maximum, data.count)
                }
                #expect(count == layout.layerSize)
            }
            #expect(chunks > 1 && maximum <= 65_536)
            try await Self.clean(cli, layout: layout)
        }
    }

    /** Descriptor sizes and exact content hashes independently refuse local corruption. */
    @Test
    func `refuses manifest config and layer corruption and wrong sizes`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let layout = try await Self.makeLayout(cli)
            let config = try #require(layout.manifest["config"] as? [String: Any])
            let configDigest = try #require(config["digest"] as? String)
            let valid = try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            #expect(valid.digest == layout.digest)
            for digest in [layout.digest, configDigest, layout.layer] {
                let blob = layout.root + "/blobs/sha256/" + digest.dropFirst(7)
                try Self.withCorruptedBlob(cli, path: blob) {
                    #expect(throws: AppsOCIFixture.Failure.digestMismatch) {
                        try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
                    }
                }
                let restored = try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
                #expect(restored.digest == layout.digest)
            }
            for field in ["config", "layers"] {
                var manifest = layout.manifest
                if field == "config" {
                    var config = try #require(manifest["config"] as? [String: Any])
                    let size = try #require(config["size"] as? Int)
                    config["size"] = size + 1
                    manifest["config"] = config
                } else {
                    var layers = try #require(manifest["layers"] as? [[String: Any]])
                    layers[0]["size"] = layout.layerSize + 1
                    manifest["layers"] = layers
                }
                let descriptor = try await Self.putJSON(cli, root: layout.root, value: manifest)
                try Self.writeIndex(cli, root: layout.root, descriptors: [descriptor])
                #expect(throws: AppsOCIFixture.Failure.sizeMismatch) {
                    try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
                }
            }
            var descriptor = try await Self.putJSON(cli, root: layout.root, value: layout.manifest)
            let size = try #require(descriptor["size"] as? Int)
            descriptor["size"] = size + 1
            try Self.writeIndex(cli, root: layout.root, descriptors: [descriptor])
            #expect(throws: AppsOCIFixture.Failure.sizeMismatch) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            try await Self.clean(cli, layout: layout)
        }
    }

    /** No platform match, distinct matches and repeated references have different outcomes. */
    @Test
    func `requires one distinct linux ARM64 image and permits repeated references`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let layout = try await Self.makeLayout(cli)
            try Self.writeIndex(cli, root: layout.root, descriptors: [])
            #expect(throws: AppsOCIFixture.Failure.noARM64Image) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            let first = try await Self.putJSON(cli, root: layout.root, value: layout.manifest)
            try Self.writeIndex(cli, root: layout.root, descriptors: [first, first])
            let repeated = try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            #expect(repeated.digest == layout.digest)
            var other = layout.manifest
            other["annotations"] = ["sh.wendy.e2e.variant": "second"]
            let second = try await Self.putJSON(cli, root: layout.root, value: other)
            try Self.writeIndex(cli, root: layout.root, descriptors: [first, second])
            #expect(throws: AppsOCIFixture.Failure.ambiguousARM64Image) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            try await Self.clean(cli, layout: layout)
        }
    }

    /** Select configuration platform from actual ARM64/AMD64 image inputs, not an index label. */
    @Test
    func `selects linux ARM64 from a real multi architecture layout`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let amd = try await Self.makeLayout(cli, architecture: "amd64")
            #expect(throws: AppsOCIFixture.Failure.noARM64Image) {
                try AppsOCIFixture.cachedARM64Image(cli, app: amd.app)
            }
            let arm = try await Self.makeLayout(cli)
            let amdDescriptor = try await Self.putJSON(cli, root: amd.root, value: amd.manifest)
            let armDescriptor = try await Self.putJSON(cli, root: arm.root, value: arm.manifest)
            let amdConfig = try #require(amd.manifest["config"] as? [String: Any])
            let configDigest = try #require(amdConfig["digest"] as? String)
            try AppsFixtureFiles.withCacheRoot(cli) { files in
                for digest in [amd.digest, configDigest, amd.layer] {
                    let suffix = "/blobs/sha256/" + digest.dropFirst(7)
                    try files.writeFile(to: arm.root + suffix, limit: 1_073_741_824) { handle in
                        _ = try files.chunks(amd.root + suffix, limit: 1_073_741_824) {
                            try handle.write(contentsOf: $0)
                        }
                    }
                }
            }
            for digest in [amd.digest, configDigest, amd.layer] {
                let suffix = "/blobs/sha256/" + digest.dropFirst(7)
                let sourceHash = try await Self.digest(
                    cli,
                    path: cli.wendyCacheDirectory + "/" + amd.root + suffix
                )
                let copiedHash = try await Self.digest(
                    cli,
                    path: cli.wendyCacheDirectory + "/" + arm.root + suffix
                )
                #expect(sourceHash == digest)
                #expect(copiedHash == digest)
            }
            try Self.writeIndex(cli, root: arm.root, descriptors: [amdDescriptor, armDescriptor])
            let selected = try AppsOCIFixture.cachedARM64Image(cli, app: arm.app)
            #expect(selected.digest == arm.digest)
            #expect(selected.layers == [.init(digest: arm.layer, size: arm.layerSize)])
            try await Self.clean(cli, layout: amd)
            try await Self.clean(cli, layout: arm)
        }
    }

    /** Unsafe descriptor paths, symlink/FIFO blobs and missing content are real refusals. */
    @Test
    func `rejects invalid digest paths missing blobs symlinks and FIFOs`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let layout = try await Self.makeLayout(cli)
            for digest in ["sha256:../control", "sha512:" + String(repeating: "0", count: 64)] {
                try Self.writeIndex(
                    cli,
                    root: layout.root,
                    descriptors: [["digest": digest, "size": 1]]
                )
                #expect(throws: AppsOCIFixture.Failure.invalidDescriptor) {
                    try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
                }
            }
            let digest = "sha256:" + String(repeating: "0", count: 64)
            let path =
                cli.wendyCacheDirectory + "/" + layout.root + "/blobs/sha256/" + digest.dropFirst(7)
            try Self.writeIndex(
                cli,
                root: layout.root,
                descriptors: [["digest": digest, "size": 1]]
            )
            #expect(throws: AppsFixtureFiles.Failure.self) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            try AppsFixtureFiles.withRoot(cli) { try $0.write(Data("control".utf8), to: "control") }
            let controlPath = try #require(cli.workingDirectory) + "/control"
            try AppsFixtureFiles.withCacheRoot(cli) {
                try $0.requireSymbolicLink(
                    layout.root + "/blobs/sha256/" + digest.dropFirst(7),
                    to: controlPath
                )
            }
            #expect(throws: AppsFixtureFiles.Failure.self) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            _ = try await AppsSmallLayoutFixture.tool(cli, "/bin/rm", [path], seconds: 180)
            _ = try await AppsSmallLayoutFixture.tool(cli, "/usr/bin/mkfifo", [path], seconds: 180)
            let start = ContinuousClock.now
            #expect(throws: AppsFixtureFiles.Failure.notRegular) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            #expect(start.duration(to: .now) < .seconds(2))
            let control = try AppsFixtureFiles.withRoot(cli) { try $0.read("control") }
            try #require(control == Data("control".utf8))
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "/bin/rm",
                ["control", path],
                seconds: 180
            )
            try await Self.clean(cli, layout: layout)
        }
    }

    /** A thrown control body still restores the original owned blob and leaves an unrelated file intact. */
    @Test
    func `restores an owned blob when the corruption control body throws`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let layout = try await Self.makeLayout(cli)
            var primary: (any Error)?
            do {
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.write(Data("retained control".utf8), to: "control")
                }
                #expect(throws: ControlFailure.intendedBody) {
                    try Self.withCorruptedBlob(
                        cli,
                        path: layout.root + "/blobs/sha256/" + layout.digest.dropFirst(7)
                    ) { throw ControlFailure.intendedBody }
                }
                let restored = try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
                #expect(restored.digest == layout.digest)
                let control = try AppsFixtureFiles.withRoot(cli) { try $0.read("control") }
                #expect(control == Data("retained control".utf8))
            } catch { primary = error }
            do { try await Self.clean(cli, layout: layout) } catch {
                Issue.record("Real OCI control cleanup failed")
                primary = primary ?? error
            }
            if let primary { throw primary }
        }
    }

    /** Native cleanup is repeatable and unlinks an owned alias without removing the sibling image or a control file. */
    @Test
    func `cleans only its OCI entry and tolerates a retry after removal`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let owned = try await Self.makeLayout(cli)
            var sibling: AppsOCIControlLayout?
            var primary: (any Error)?
            do {
                let other = try await Self.makeLayout(cli)
                sibling = other
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.write(Data("retained control".utf8), to: "control")
                }
                let ownedPath = cli.wendyCacheDirectory + "/" + owned.root
                let missingBefore = try Self.cachePathIsMissing(ownedPath)
                #expect(!missingBefore)
                try await Self.clean(cli, layout: owned)
                let absent = try Self.cachePathIsMissing(ownedPath)
                #expect(absent)
                try AppsFixtureFiles.withCacheRoot(cli) {
                    try $0.requireSymbolicLink(
                        owned.root,
                        to: cli.wendyCacheDirectory + "/" + other.root
                    )
                }
                let aliasMissing = try Self.cachePathIsMissing(ownedPath)
                #expect(!aliasMissing)
                try await Self.clean(cli, layout: owned)
                try await Self.clean(cli, layout: owned)
                try AppsFixtureFiles.withCacheRoot(cli) {
                    try $0.requireSymbolicLink(
                        owned.root,
                        to: cli.wendyCacheDirectory + "/uncreated-" + UUID().uuidString
                    )
                }
                let danglingMissing = try Self.cachePathIsMissing(ownedPath)
                #expect(!danglingMissing)
                try await Self.clean(cli, layout: owned)
                let retained = try AppsOCIFixture.cachedARM64Image(cli, app: other.app)
                #expect(retained.digest == other.digest)
                let control = try AppsFixtureFiles.withRoot(cli) { try $0.read("control") }
                #expect(control == Data("retained control".utf8))
                try AppsFixtureFiles.withRoot(cli) { files in
                    for name in [
                        "main.go", "server", "version.txt", "layer.tar", "descriptor.json",
                    ] {
                        let exists = try files.regularFileExists(name)
                        #expect(!exists)
                    }
                }
            } catch { primary = error }
            for layout in [owned, sibling].compactMap({ $0 }) {
                do { try await Self.clean(cli, layout: layout) } catch {
                    Issue.record("Real OCI control cleanup failed")
                    primary = primary ?? error
                }
            }
            if let primary { throw primary }
        }
    }

    /** Optional real exported images supplement the constructed real-byte fixture; no daemon is consulted. */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_OCI_LAYOUT"] != nil))
    func `reads an actual supplied exported layout without Docker inspection`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let source = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_APPS_OCI_LAYOUT"]
            )
            let app = "sh.wendy.e2e.supplied"
            try (await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)).requireSuccess()
            let root = "ocilayout/" + app + "-linux_arm64"
            let destination = cli.wendyCacheDirectory + "/" + root
            try Self.makeCacheDirectory(cli, root: root)
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "/bin/cp",
                ["-R", source + "/.", destination + "/"],
                seconds: 180
            )
            let image = try AppsOCIFixture.cachedARM64Image(cli, app: app)
            #expect(!image.layers.isEmpty)
            let expected = try await Self.digest(
                cli,
                path: destination + "/blobs/sha256/" + image.digest.dropFirst(7)
            )
            #expect(image.digest == expected)
            for layer in image.layers {
                let observed = try await Self.digest(
                    cli,
                    path: destination + "/blobs/sha256/" + layer.digest.dropFirst(7)
                )
                #expect(observed == layer.digest)
            }
            try await Self.removeCacheEntry(cli, root: root)
        }
    }

    private static func makeLayout(
        _ cli: WendyE2ESession,
        nested: Bool = false,
        architecture: String = "arm64"
    ) async throws -> AppsOCIControlLayout {
        let app = "sh.wendy.e2e.oci-" + UUID().uuidString.lowercased()
        let root = "ocilayout/\(app)-linux_arm64"
        let source = URL(fileURLWithPath: AppsDeploymentFixture.observerPath)
            .deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent(".github/ci-tests/apps-deployments-small/main.go").path
        try (await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)).requireSuccess()
        let sample = URL(fileURLWithPath: source)
        let bytes = try AppsFixtureFiles.withDirectory(
            cli,
            path: sample.deletingLastPathComponent().path
        ) { try $0.read(sample.lastPathComponent) }
        try makeCacheDirectory(cli, root: root)
        try AppsFixtureFiles.withRoot(cli) { files in
            try files.write(bytes, to: "main.go")
            try files.write(Data("1.0.0\n".utf8), to: "version.txt")
        }
        // tool inherits the native session; pass only the explicit overrides.
        // cli.env may contain deferred PATH expansion, not a resolved value.
        let environment = [
            "CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": architecture,
            "GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local",
        ]
        _ = try await AppsSmallLayoutFixture.tool(
            cli,
            "go",
            [
                "build", "-trimpath", "-buildvcs=false", "-ldflags",
                "-s -w -X main.imageVersion=1.0.0", "-o", "server", "main.go",
            ],
            environment: environment,
            seconds: 180
        )
        var header = Data()
        try AppsFixtureFiles.withRoot(cli) { files in
            _ = try files.chunks("server", limit: 64 * 1_048_576) { chunk in
                if header.count < 20 { header.append(chunk.prefix(20 - header.count)) }
            }
        }
        try #require(header.count == 20 && Array(header.prefix(4)) == [0x7f, 0x45, 0x4c, 0x46])
        try #require(header[18] == (architecture == "arm64" ? 183 : 62) && header[19] == 0)
        _ = try await AppsSmallLayoutFixture.tool(
            cli,
            "/usr/bin/tar",
            ["-cf", "layer.tar", "server", "version.txt"],
            seconds: 180
        )
        let layer = try await digest(cli, path: "layer.tar")
        // Keep the independent system size/hash oracles separate from the
        // streamed native verifier under test.
        let counted = try await AppsSmallLayoutFixture.tool(
            cli,
            "/usr/bin/wc",
            ["-c", "layer.tar"],
            seconds: 180
        )
        let count = try #require(counted.split(whereSeparator: \.isWhitespace).first)
        let size = try #require(Int64(count))
        try AppsFixtureFiles.withCacheRoot(cli) { destinationFiles in
            try destinationFiles.writeFile(
                to: root + "/blobs/sha256/" + layer.dropFirst(7),
                limit: 1_073_741_824
            ) { handle in
                try AppsFixtureFiles.withRoot(cli) { sourceFiles in
                    _ = try sourceFiles.chunks("layer.tar", limit: 1_073_741_824) {
                        try handle.write(contentsOf: $0)
                    }
                }
            }
        }
        let config = try await putJSON(
            cli,
            root: root,
            value: [
                "architecture": architecture, "os": "linux", "config": ["Entrypoint": ["/server"]],
                "rootfs": ["type": "layers", "diff_ids": [layer]],
            ]
        )
        let manifest: [String: Any] = [
            "schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
            "config": config,
            "layers": [
                [
                    "digest": layer, "size": size,
                    "mediaType": "application/vnd.oci.image.layer.v1.tar",
                ]
            ],
        ]
        let descriptor = try await putJSON(cli, root: root, value: manifest)
        if nested {
            let index = try await putJSON(
                cli,
                root: root,
                value: ["schemaVersion": 2, "manifests": [descriptor]]
            )
            try writeIndex(cli, root: root, descriptors: [index])
        } else {
            try writeIndex(cli, root: root, descriptors: [descriptor])
        }
        let manifestDigest = try #require(descriptor["digest"] as? String)
        return AppsOCIControlLayout(
            app: app,
            root: root,
            manifest: manifest,
            digest: manifestDigest,
            layer: layer,
            layerSize: size
        )
    }

    private static func putJSON(
        _ cli: WendyE2ESession,
        root: String,
        value: [String: Any]
    ) async throws -> [String: Any] {
        let data = try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys])
        try AppsFixtureFiles.withRoot(cli) { try $0.write(data, to: "descriptor.json") }
        let digest = try await self.digest(cli, path: "descriptor.json")
        try AppsFixtureFiles.withCacheRoot(cli) {
            try $0.write(data, to: root + "/blobs/sha256/" + digest.dropFirst(7))
        }
        return ["digest": digest, "size": data.count]
    }

    private static func writeIndex(
        _ cli: WendyE2ESession,
        root: String,
        descriptors: [[String: Any]]
    ) throws {
        let data = try JSONSerialization.data(
            withJSONObject: ["schemaVersion": 2, "manifests": descriptors],
            options: [.sortedKeys]
        )
        try AppsFixtureFiles.withCacheRoot(cli) { try $0.write(data, to: root + "/index.json") }
    }

    private static func digest(_ cli: WendyE2ESession, path: String) async throws -> String {
        #if os(macOS)
            let executable = "/usr/bin/shasum"
            let arguments = ["-a", "256", path]
        #else
            let executable = "/usr/bin/sha256sum"
            let arguments = [path]
        #endif
        let output = try await AppsSmallLayoutFixture.tool(
            cli,
            executable,
            arguments,
            seconds: 180
        )
        let value = try #require(output.split(whereSeparator: \.isWhitespace).first)
        try #require(value.count == 64)
        return "sha256:" + value
    }

    /// Control data only: preserve the same regular file's permissions
    /// and length. Restore even when mutation/body fails; restoration errors
    /// remain failures instead of being swallowed by a best-effort defer.
    private static func withCorruptedBlob(
        _ cli: WendyE2ESession,
        path: String,
        _ body: () throws -> Void
    ) throws {
        try AppsFixtureFiles.withCacheRoot(cli) { files in
            let limit = 65 * 1_048_576
            let original = try files.read(path, limit: limit)
            guard let first = original.first, first != 0x58 else {
                throw ControlFailure.invalidFixture
            }
            var changed = original
            changed[changed.startIndex] = 0x58
            var primary: (any Error)?
            do {
                try files.overwrite(changed, to: path, limit: limit)
                try body()
            } catch { primary = error }
            do { try files.overwrite(original, to: path, limit: limit) } catch {
                Issue.record("Owned OCI blob restoration failed")
                primary = primary ?? error
            }
            if let primary { throw primary }
        }
    }

    private static func makeCacheDirectory(_ cli: WendyE2ESession, root: String) throws {
        let home = try #require(cli.env["HOME"])
        try #require(cli.wendyCacheDirectory.hasPrefix(home + "/"))
        let cache = String(cli.wendyCacheDirectory.dropFirst(home.count + 1))
        try AppsFixtureFiles.withDirectory(cli, path: home) { files in
            var prefix = ""
            for component in (cache + "/" + root + "/blobs/sha256").split(separator: "/") {
                prefix = prefix.isEmpty ? String(component) : prefix + "/" + component
                try files.makeDirectory(prefix)
            }
        }
    }

    /// Metadata only. Permission and other I/O failures must not establish
    /// absence; accept only the standard missing-file errors.
    private static func cachePathIsMissing(_ path: String) throws -> Bool {
        do {
            _ = try FileManager.default.attributesOfItem(atPath: path)
            return false
        } catch let error as CocoaError
            where error.code == .fileNoSuchFile || error.code == .fileReadNoSuchFile
        {
            return true
        }
    }

    private static func removeCacheEntry(_ cli: WendyE2ESession, root: String) async throws {
        guard root.hasPrefix("ocilayout/sh.wendy.e2e."), root.hasSuffix("-linux_arm64"),
            root.split(separator: "/", omittingEmptySubsequences: false).count == 2,
            !root.utf8.contains(0)
        else { throw ControlFailure.invalidFixture }
        let path = cli.wendyCacheDirectory + "/" + root
        _ = try await AppsSmallLayoutFixture.tool(cli, "/bin/rm", ["-rf", path], seconds: 180)
        let absent = try cachePathIsMissing(path)
        try #require(absent, "Owned OCI cache entry must be absent after cleanup")
    }

    private static func clean(_ cli: WendyE2ESession, layout: AppsOCIControlLayout) async throws {
        try await removeCacheEntry(cli, root: layout.root)
        _ = try await AppsSmallLayoutFixture.tool(
            cli,
            "/bin/rm",
            ["-f", "main.go", "server", "version.txt", "layer.tar", "descriptor.json"],
            seconds: 180
        )
    }
}

private struct AppsOCIControlLayout {
    let app: String
    let root: String
    let manifest: [String: Any]
    let digest: String
    let layer: String
    let layerSize: Int64
}
