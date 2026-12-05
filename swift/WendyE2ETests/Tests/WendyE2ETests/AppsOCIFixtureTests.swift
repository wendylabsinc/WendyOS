import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsOCIFixtureTests {
    private struct Layout {
        let app: String
        let root: String
        let manifest: [String: Any]
        let digest: String
        let layer: String
        let layerSize: Int64
    }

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
            for digest in [layout.digest, configDigest, layout.layer] {
                let blob =
                    cli.wendyCacheDirectory + "/" + layout.root + "/blobs/sha256/"
                    + digest.dropFirst(7)
                let quoted = AppsDeploymentFixture.quote(blob)
                try await cli.sh(
                    "cp \(quoted) blob-backup && printf X | dd of=\(quoted) bs=1 count=1 conv=notrunc 2>/dev/null"
                )
                #expect(throws: AppsOCIFixture.Failure.digestMismatch) {
                    try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
                }
                try await cli.sh("cp blob-backup \(quoted) && rm blob-backup")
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
            let source = AppsDeploymentFixture.quote(
                cli.wendyCacheDirectory + "/" + amd.root + "/blobs/sha256"
            )
            let destination = AppsDeploymentFixture.quote(
                cli.wendyCacheDirectory + "/" + arm.root + "/blobs/sha256"
            )
            try await cli.sh("cp \(source)/* \(destination)/")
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
            try await cli.sh(
                "printf control > control && ln -s \"$PWD/control\" \(AppsDeploymentFixture.quote(path))"
            )
            #expect(throws: AppsFixtureFiles.Failure.self) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            try await cli.sh(
                "rm \(AppsDeploymentFixture.quote(path)) && mkfifo \(AppsDeploymentFixture.quote(path))"
            )
            let start = ContinuousClock.now
            #expect(throws: AppsFixtureFiles.Failure.notRegular) {
                try AppsOCIFixture.cachedARM64Image(cli, app: layout.app)
            }
            #expect(start.duration(to: .now) < .seconds(2))
            try await cli.sh(
                "test \"$(cat control)\" = control && rm control \(AppsDeploymentFixture.quote(path))"
            )
            try await Self.clean(cli, layout: layout)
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
            let destination = cli.wendyCacheDirectory + "/ocilayout/" + app + "-linux_arm64"
            try await cli.sh(
                "mkdir -p \(AppsDeploymentFixture.quote(destination)) && cp -R \(AppsDeploymentFixture.quote(source))/. \(AppsDeploymentFixture.quote(destination))/"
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
            try await cli.sh(
                "rm -rf \(AppsDeploymentFixture.quote(destination)) && test ! -e \(AppsDeploymentFixture.quote(destination))"
            )
        }
    }

    private static func makeLayout(
        _ cli: WendyE2ESession,
        nested: Bool = false,
        architecture: String = "arm64"
    ) async throws -> Layout {
        let app = "sh.wendy.e2e.oci-" + UUID().uuidString.lowercased()
        let root = "ocilayout/\(app)-linux_arm64"
        let destination = cli.wendyCacheDirectory + "/" + root
        let source = URL(fileURLWithPath: AppsDeploymentFixture.observerPath)
            .deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent(".github/ci-tests/apps-deployments-small/main.go").path
        try await cli.sh(
            "mkdir -p \(AppsDeploymentFixture.quote(destination + "/blobs/sha256")) && cp \(AppsDeploymentFixture.quote(source)) main.go && printf '1.0.0\\n' > version.txt"
        )
        let built = try await AppsDeploymentFixture.command(
            cli,
            "env CGO_ENABLED=0 GOOS=linux GOARCH=\(architecture) GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go build -trimpath -buildvcs=false -ldflags '-s -w -X main.imageVersion=1.0.0' -o server main.go"
        )
        try built.requireSuccess()
        var header = Data()
        try AppsFixtureFiles.withRoot(cli) { files in
            _ = try files.chunks("server", limit: 64 * 1_048_576) { chunk in
                if header.count < 20 { header.append(chunk.prefix(20 - header.count)) }
            }
        }
        try #require(header.count == 20 && Array(header.prefix(4)) == [0x7f, 0x45, 0x4c, 0x46])
        try #require(header[18] == (architecture == "arm64" ? 183 : 62) && header[19] == 0)
        try await cli.sh("tar -cf layer.tar server version.txt")
        let layer = try await digest(cli, path: "layer.tar")
        let size = try await cli.sh("wc -c < layer.tar") { result in
            try result.requireSuccess()
            return try #require(
                Int64(result.stdout.trimmingCharacters(in: .whitespacesAndNewlines))
            )
        }
        try await cli.sh(
            "cp layer.tar \(AppsDeploymentFixture.quote(destination + "/blobs/sha256/" + layer.dropFirst(7)))"
        )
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
        return Layout(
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
            let operation = "shasum -a 256 "
        #else
            let operation = "sha256sum "
        #endif
        return try await cli.sh(operation + AppsDeploymentFixture.quote(path)) { result in
            try result.requireSuccess()
            let value = try #require(result.stdout.split(whereSeparator: \.isWhitespace).first)
            try #require(value.count == 64)
            return "sha256:" + value
        }
    }

    private static func clean(_ cli: WendyE2ESession, layout: Layout) async throws {
        let path = cli.wendyCacheDirectory + "/" + layout.root
        try await cli.sh(
            "rm -rf \(AppsDeploymentFixture.quote(path)) && test ! -e \(AppsDeploymentFixture.quote(path)) && rm -f main.go server version.txt layer.tar descriptor.json"
        )
    }
}
