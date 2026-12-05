import Foundation
import Testing
import WendyE2ETesting

@Suite(
    .serialized,
    .enabled(
        if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .macOS
            && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_OCI_LAYOUT"] != nil
    )
)
struct AppsLargeLayoutFixtureTests {
    /** Real exported ARM64 filesystem, two ordinary overlay layers and fresh random file data. */
    @Test
    func `preserves the real filesystem and final overlay with incompressible single layer data`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let base = try await Self.base(cli)
            let original = try AppsFixtureFiles.withDirectory(cli, path: base) {
                try AppsOCIFixture.arm64Image($0)
            }
            for value in ["earlier", "final"] {
                let directory = try await cli.run(
                    executable: "/bin/mkdir",
                    arguments: ["-p", "overlay/app"],
                    timeoutSeconds: 180
                )
                try directory.requireSuccess()
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.overwrite(Data(value.utf8), to: "overlay/app/preserved.txt")
                }
                let mode = try await cli.run(
                    executable: "/bin/chmod",
                    arguments: ["751", "overlay/app/preserved.txt"],
                    timeoutSeconds: 180
                )
                try mode.requireSuccess()
                let archive = try await cli.run(
                    executable: "/usr/bin/tar",
                    arguments: ["-cf", "overlay.tar", "-C", "overlay", "app/preserved.txt"],
                    timeoutSeconds: 180
                )
                try archive.requireSuccess()
                try await Self.appendLayer(
                    cli,
                    base: base,
                    path: "overlay.tar",
                    media: "application/vnd.oci.image.layer.v1.tar"
                )
            }
            let before = try await Self.fingerprint(cli, base: base)
            let output = try #require(cli.workingDirectory) + "/large"
            let result = try await AppsLargeLayoutFixture.prepare(
                cli,
                base: base,
                output: output,
                paddingMiB: 32
            )
            #expect(result.paddingBytes == 32 * 1_048_576)
            #expect(result.largeLayer.size > result.paddingBytes)
            let image = try AppsFixtureFiles.withDirectory(cli, path: output) {
                try AppsOCIFixture.arm64Image($0)
            }
            #expect(image.layers == [result.largeLayer])
            #expect(image.digest == result.manifest.digest)
            try await Self.checkDigest(
                cli,
                path: output + "/" + Self.blob(image.digest),
                expected: result.manifest
            )
            struct Manifest: Decodable { let config: AppsOCIFixture.Layer }
            let metadata = try AppsFixtureFiles.withDirectory(cli, path: output) {
                try JSONDecoder().decode(Manifest.self, from: $0.read(Self.blob(image.digest)))
            }
            try await Self.checkDigest(
                cli,
                path: output + "/" + Self.blob(image.configDigest),
                expected: metadata.config
            )
            try await Self.checkDigest(
                cli,
                path: output + "/" + Self.blob(result.largeLayer.digest),
                expected: result.largeLayer
            )
            let layerPath = output + "/" + Self.blob(result.largeLayer.digest)
            let layer = AppsDeploymentFixture.quote(layerPath)
            let sourceArchivePaths = original.layers.map {
                base + "/" + Self.blob($0.digest)
            }
            let sourceArchives = sourceArchivePaths.map { AppsDeploymentFixture.quote($0) }
            var sourceEntries = ""
            for source in sourceArchives {
                sourceEntries += try await cli.sh("tar --numeric-owner -tvf \(source)") { result in
                    try result.requireSuccess()
                    return result.stdout
                }
            }
            let mergedEntries = try await cli.sh("tar --numeric-owner -tvf \(layer)") { result in
                try result.requireSuccess()
                return result.stdout
            }
            #expect(
                mergedEntries.hasPrefix(sourceEntries),
                "Original archive entries keep modes, owners, timestamps and sizes"
            )
            let directories = try await cli.run(
                executable: "/bin/mkdir",
                arguments: ["verify", "original"],
                timeoutSeconds: 180
            )
            try directories.requireSuccess()
            let extracted = try await cli.run(
                executable: "/usr/bin/tar",
                arguments: ["-xpf", layerPath, "-C", "verify", "--no-same-owner"],
                timeoutSeconds: 180
            )
            try extracted.requireSuccess()
            for source in sourceArchivePaths {
                let original = try await cli.run(
                    executable: "/usr/bin/tar",
                    arguments: ["-xpf", source, "-C", "original", "--no-same-owner"],
                    timeoutSeconds: 180
                )
                try original.requireSuccess()
            }
            try await cli.sh(
                "cmp original/app/server verify/app/server && cmp original/app/version.txt verify/app/version.txt && test \"$(cat verify/app/preserved.txt)\" = final && gzip -t \(layer)"
            )
            var header = Data()
            try AppsFixtureFiles.withRoot(cli) { files in
                _ = try files.chunks("verify/app/server", limit: 64 * 1_048_576) { chunk in
                    if header.count < 20 { header.append(chunk.prefix(20 - header.count)) }
                }
            }
            try #require(header.count == 20 && Array(header.prefix(4)) == [0x7f, 0x45, 0x4c, 0x46])
            #expect(
                header[18] == 183 && header[19] == 0,
                "The preserved executable is real ARM64 ELF"
            )
            let attrs = try FileManager.default.attributesOfItem(atPath: output + "/index.json")
            #expect((attrs[.size] as? NSNumber)?.intValue ?? 0 > 0)
            let cwd = try #require(cli.workingDirectory)
            let payload = try FileManager.default.attributesOfItem(
                atPath: cwd + "/verify/app/e2e-upload-padding.bin"
            )
            #expect((payload[.size] as? NSNumber)?.int64Value == result.paddingBytes)
            #expect((payload[.posixPermissions] as? NSNumber)?.intValue == 0o444)
            let preserved = try FileManager.default.attributesOfItem(
                atPath: cwd + "/verify/app/preserved.txt"
            )
            #expect((preserved[.posixPermissions] as? NSNumber)?.intValue == 0o751)
            let expectedMode =
                try FileManager.default.attributesOfItem(atPath: cwd + "/original/app/server")[
                    .posixPermissions
                ] as? NSNumber
            let actualMode =
                try FileManager.default.attributesOfItem(atPath: cwd + "/verify/app/server")[
                    .posixPermissions
                ] as? NSNumber
            #expect(expectedMode == actualMode)
            let paddingDigest = try await cli.sh("shasum -a 256 verify/app/e2e-upload-padding.bin")
            { result in
                try result.requireSuccess()
                return "sha256:"
                    + (try #require(result.stdout.split(whereSeparator: \.isWhitespace).first))
            }
            #expect(paddingDigest == result.paddingDigest)
            let rawDigest = try await cli.sh("gzip -dc \(layer) | shasum -a 256") { result in
                try result.requireSuccess()
                return "sha256:"
                    + (try #require(result.stdout.split(whereSeparator: \.isWhitespace).first))
            }
            let config = try AppsFixtureFiles.withDirectory(cli, path: output) { files in
                try JSONSerialization.jsonObject(with: files.read(Self.blob(image.configDigest)))
                    as? [String: Any]
            }
            let rootfs = try #require(config?["rootfs"] as? [String: Any])
            #expect(rootfs["diff_ids"] as? [String] == [rawDigest])
            #expect(try await Self.fingerprint(cli, base: base) == before)
            try await cli.sh(
                "test -z \"$(find . -maxdepth 1 -name '.e2e-large-*' -print)\" && rm -rf large base verify original overlay overlay.tar && test ! -e large && test ! -e base"
            )
        }
    }

    /** Refusals leave existing outputs, the real source and staging-parent contents intact. */
    @Test
    func `refuses existing output invalid bounds malformed descriptors archives and whiteouts`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let base = try await Self.base(cli)
            let cwd = try #require(cli.workingDirectory)
            let output = cwd + "/large"
            let before = try await Self.fingerprint(cli, base: base)
            let existing = try await cli.run(
                executable: "/bin/mkdir",
                arguments: ["large"],
                timeoutSeconds: 180
            )
            try existing.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) {
                try $0.overwrite(Data("control".utf8), to: "large/control")
            }
            await #expect(throws: AppsLargeLayoutFixture.Failure.outputExists) {
                try await AppsLargeLayoutFixture.prepare(
                    cli,
                    base: base,
                    output: output,
                    paddingMiB: 32
                )
            }
            try await cli.sh("test \"$(cat large/control)\" = control && rm -rf large")
            await #expect(throws: AppsLargeLayoutFixture.Failure.invalidInput) {
                try await AppsLargeLayoutFixture.prepare(
                    cli,
                    base: base,
                    output: base + "/nested",
                    paddingMiB: 32
                )
            }
            await #expect(throws: AppsLargeLayoutFixture.Failure.invalidInput) {
                try await AppsLargeLayoutFixture.prepare(
                    cli,
                    base: base,
                    output: output,
                    paddingMiB: 31
                )
            }
            #expect(try await Self.fingerprint(cli, base: base) == before)
            let backup = try await cli.run(
                executable: "/bin/cp",
                arguments: ["base/index.json", "original-index"],
                timeoutSeconds: 180
            )
            try backup.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) {
                try $0.overwrite(Data("not JSON".utf8), to: "base/index.json")
            }
            await #expect(throws: AppsOCIFixture.Failure.invalidLayout) {
                try await AppsLargeLayoutFixture.prepare(
                    cli,
                    base: base,
                    output: output,
                    paddingMiB: 32
                )
            }
            let restored = try await cli.run(
                executable: "/bin/mv",
                arguments: ["original-index", "base/index.json"],
                timeoutSeconds: 180
            )
            try restored.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) {
                try $0.overwrite(Data("not a tar archive".utf8), to: "bad-layer")
            }
            try await Self.appendLayer(
                cli,
                base: base,
                path: "bad-layer",
                media: "application/vnd.oci.image.layer.v1.tar"
            )
            await #expect(throws: AppsLargeLayoutFixture.Failure.toolFailed) {
                try await AppsLargeLayoutFixture.prepare(
                    cli,
                    base: base,
                    output: output,
                    paddingMiB: 32
                )
            }
            let removed = try await cli.run(
                executable: "/bin/rm",
                arguments: ["-rf", "base"],
                timeoutSeconds: 180
            )
            try removed.requireSuccess()
            _ = try await Self.base(cli)
            await #expect(throws: AppsLargeLayoutFixture.Failure.outputExists) {
                try await AppsLargeLayoutFixture.prepare(
                    cli,
                    base: base,
                    output: output,
                    paddingMiB: 32,
                    beforePublication: {
                        try Data("racing owned control".utf8).write(
                            to: URL(fileURLWithPath: output)
                        )
                    }
                )
            }
            try await cli.sh("test \"$(cat large)\" = 'racing owned control' && rm large")
            try await cli.sh(
                "rm -rf base && test ! -e large && test -z \"$(find . -maxdepth 1 -name '.e2e-large-*' -print)\""
            )
            _ = try await Self.base(cli)
            let whiteout = try await cli.run(
                executable: "/bin/mkdir",
                arguments: ["whiteout"],
                timeoutSeconds: 180
            )
            try whiteout.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) {
                try $0.overwrite(Data("removed".utf8), to: "whiteout/.wh.control")
            }
            let archive = try await cli.run(
                executable: "/usr/bin/tar",
                arguments: ["-cf", "whiteout.tar", "-C", "whiteout", ".wh.control"],
                timeoutSeconds: 180
            )
            try archive.requireSuccess()
            try await Self.appendLayer(
                cli,
                base: base,
                path: "whiteout.tar",
                media: "application/vnd.oci.image.layer.v1.tar"
            )
            await #expect(throws: AppsLargeLayoutFixture.Failure.whiteout) {
                try await AppsLargeLayoutFixture.prepare(
                    cli,
                    base: base,
                    output: output,
                    paddingMiB: 32
                )
            }
            try await cli.sh(
                "test ! -e large && test -z \"$(find . -maxdepth 1 -name '.e2e-large-*' -print)\" && rm -rf base whiteout whiteout.tar bad-layer && test ! -e base"
            )
        }
    }

    private static func base(_ cli: WendyE2ESession) async throws -> String {
        let source = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_APPS_OCI_LAYOUT"])
        let copied = try await cli.run(
            executable: "/bin/cp",
            arguments: ["-R", source, "base"],
            timeoutSeconds: 180
        )
        try copied.requireSuccess()
        return try #require(cli.workingDirectory) + "/base"
    }

    private static func fingerprint(_ cli: WendyE2ESession, base: String) async throws -> String {
        try await cli.sh(
            "find \(AppsDeploymentFixture.quote(base)) -type f -exec shasum -a 256 {} \\; | sort"
        ) { result in
            try result.requireSuccess()
            try #require(result.stderr.isEmpty && !result.stdout.isEmpty)
            return result.stdout
        }
    }

    private static func blob(_ digest: String) -> String { "blobs/sha256/" + digest.dropFirst(7) }

    private static func checkDigest(
        _ cli: WendyE2ESession,
        path: String,
        expected: AppsOCIFixture.Layer? = nil
    ) async throws {
        let digest = try await cli.sh("shasum -a 256 \(AppsDeploymentFixture.quote(path))") {
            result in
            try result.requireSuccess()
            return "sha256:"
                + (try #require(result.stdout.split(whereSeparator: \.isWhitespace).first))
        }
        #expect(path.hasSuffix(String(digest.dropFirst(7))))
        if let expected {
            #expect(digest == expected.digest)
            let size = try FileManager.default.attributesOfItem(atPath: path)[.size] as? NSNumber
            #expect(size?.int64Value == expected.size)
        }
    }

    private static func appendLayer(
        _ cli: WendyE2ESession,
        base: String,
        path: String,
        media: String
    ) async throws {
        let data = try AppsFixtureFiles.withRoot(cli) { try $0.read(path) }
        try AppsFixtureFiles.withDirectory(cli, path: base) { files in
            func object(_ path: String) throws -> [String: Any] {
                try #require(JSONSerialization.jsonObject(with: files.read(path)) as? [String: Any])
            }
            func store(_ object: [String: Any]) throws -> [String: Any] {
                let bytes = try JSONSerialization.data(
                    withJSONObject: object,
                    options: [.sortedKeys]
                )
                try files.write(bytes, to: "descriptor.json")
                let d = try AppsOCIFixture.digest(files, path: "descriptor.json")
                try files.write(bytes, to: blob(d.digest))
                return ["digest": d.digest, "size": d.size]
            }
            let layer = try AppsFixtureFiles.withRoot(cli) {
                try AppsOCIFixture.digest($0, path: path)
            }
            try files.write(data, to: blob(layer.digest))
            var index = try object("index.json")
            var refs = try #require(index["manifests"] as? [[String: Any]])
            let manifestDigest = try #require(refs[0]["digest"] as? String)
            var manifest = try object(blob(manifestDigest))
            let configRef = try #require(manifest["config"] as? [String: Any])
            let configDigest = try #require(configRef["digest"] as? String)
            var config = try object(blob(configDigest))
            var rootfs = try #require(config["rootfs"] as? [String: Any])
            var ids = try #require(rootfs["diff_ids"] as? [String])
            ids.append(layer.digest)
            rootfs["diff_ids"] = ids
            config["rootfs"] = rootfs
            manifest["config"] = configRef.merging(try store(config)) { _, new in new }
            var layers = try #require(manifest["layers"] as? [[String: Any]])
            layers.append(["digest": layer.digest, "size": layer.size, "mediaType": media])
            manifest["layers"] = layers
            refs[0] = refs[0].merging(try store(manifest)) { _, new in new }
            index["manifests"] = refs
            try files.write(
                JSONSerialization.data(withJSONObject: index, options: [.sortedKeys]),
                to: "index.json"
            )
        }
    }
}
