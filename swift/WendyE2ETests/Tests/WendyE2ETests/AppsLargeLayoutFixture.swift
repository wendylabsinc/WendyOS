import Foundation
import WendyE2ETesting

#if os(macOS)
    import Darwin
#endif

/// Offline preparation only. bsdtar copies archive entries without extracting
/// the supplied filesystem; gzip and all working files belong to this staging scope.
enum AppsLargeLayoutFixture {
    enum Failure: Error, Equatable {
        case unsupportedTools, invalidInput, outputExists, archivePath, whiteout, toolFailed,
            toolTimedOut, toolTerminated, publicationFailed
    }

    struct CleanupFailure: Error {
        let primary: (any Error)?
        let cleanup: any Error
    }

    struct Result: Codable, Sendable {
        let layout: String
        let manifest: AppsOCIFixture.Layer
        let largeLayer: AppsOCIFixture.Layer
        let paddingBytes: Int64
        let paddingDigest: String
    }

    static func prepare(
        _ cli: WendyE2ESession,
        base: String,
        output: String,
        paddingMiB: Int = 48,
        beforePublication: (@Sendable () throws -> Void)? = nil
    ) async throws -> Result {
        #if os(macOS)
            guard cli.machine.isLocal, (32...256).contains(paddingMiB),
                base.hasPrefix("/"), output.hasPrefix("/"),
                !base.utf8.contains(0), !output.utf8.contains(0)
            else { throw Failure.invalidInput }
            let final = URL(fileURLWithPath: output).standardizedFileURL
            let sourceRoot = URL(fileURLWithPath: base).standardizedFileURL.path
            guard final.path != sourceRoot, !final.path.hasPrefix(sourceRoot + "/") else {
                throw Failure.invalidInput
            }
            var info = stat()
            guard lstat(final.path, &info) != 0, errno == ENOENT else {
                throw Failure.outputExists
            }
            // Validate parent and base as actual directories before creating anything.
            _ = try AppsFixtureFiles.withDirectory(
                cli,
                path: final.deletingLastPathComponent().path
            ) { _ in true }
            let source = try AppsFixtureFiles.withDirectory(cli, path: base) { files in
                let image = try AppsOCIFixture.arm64Image(files)
                let index = try object(files.read("index.json"))
                guard let descriptors = index["manifests"] as? [[String: Any]],
                    descriptors.count == 1,
                    descriptors[0]["digest"] as? String == image.digest, !image.layers.isEmpty
                else { throw Failure.invalidInput }
                let manifest = try object(files.read(blob(image.digest)))
                let config = try object(files.read(blob(image.configDigest)))
                let layout = try files.read("oci-layout")
                guard try object(layout)["imageLayoutVersion"] as? String == "1.0.0" else {
                    throw Failure.invalidInput
                }
                return (image, index, manifest, config, layout)
            }
            let version = try await tool(cli, "/usr/bin/tar", ["--version"])
            guard version.contains("bsdtar") else { throw Failure.unsupportedTools }
            let stage = final.deletingLastPathComponent().appendingPathComponent(
                ".e2e-large-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: stage,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            var value: Result?
            var primary: (any Error)?
            do {
                let layout = stage.appendingPathComponent("layout")
                let padding = stage.appendingPathComponent("padding/app")
                try FileManager.default.createDirectory(
                    at: layout.appendingPathComponent("blobs/sha256"),
                    withIntermediateDirectories: true
                )
                try FileManager.default.createDirectory(
                    at: padding,
                    withIntermediateDirectories: true
                )
                var archives: [String] = []
                for (offset, layer) in source.0.layers.enumerated() {
                    let name = "base-\(offset)"
                    try AppsFixtureFiles.withDirectory(cli, path: stage.path) { destination in
                        try destination.writeFile(to: name, limit: 1_073_741_824) { handle in
                            try AppsFixtureFiles.withDirectory(cli, path: base) { files in
                                _ = try files.chunks(blob(layer.digest), limit: 1_073_741_824) {
                                    try handle.write(contentsOf: $0)
                                }
                            }
                        }
                        guard try AppsOCIFixture.digest(destination, path: name) == layer else {
                            throw AppsOCIFixture.Failure.digestMismatch
                        }
                    }
                    let path = stage.appendingPathComponent(name).path
                    let listing = try await tool(cli, "/usr/bin/tar", ["-tf", path])
                    for entry in listing.split(whereSeparator: \.isNewline) {
                        let parts = entry.split(separator: "/")
                        guard !entry.hasPrefix("/"), !parts.contains("..") else {
                            throw Failure.archivePath
                        }
                        guard !parts.contains(where: { $0.hasPrefix(".wh.") }) else {
                            throw Failure.whiteout
                        }
                        guard !entry.hasSuffix("app/e2e-upload-padding.bin") else {
                            throw Failure.invalidInput
                        }
                    }
                    archives.append("@" + path)
                }
                let bytes = Int64(paddingMiB) * 1_048_576
                try AppsFixtureFiles.withDirectory(cli, path: stage.path) { files in
                    try files.writeFile(to: "padding/app/e2e-upload-padding.bin", limit: bytes) {
                        handle in
                        let random = try FileHandle(
                            forReadingFrom: URL(fileURLWithPath: "/dev/urandom")
                        )
                        defer { try? random.close() }
                        var remaining = bytes
                        while remaining > 0 {
                            try Task.checkCancellation()
                            guard
                                let data = try random.read(upToCount: Int(min(65_536, remaining))),
                                !data.isEmpty
                            else {
                                throw AppsFixtureFiles.Failure.io
                            }
                            try handle.write(contentsOf: data)
                            remaining -= Int64(data.count)
                        }
                    }
                }
                let paddingDigest = try AppsFixtureFiles.withDirectory(cli, path: stage.path) {
                    try AppsOCIFixture.digest($0, path: "padding/app/e2e-upload-padding.bin").digest
                }
                let payload = padding.appendingPathComponent("e2e-upload-padding.bin")
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o444, .modificationDate: Date(timeIntervalSince1970: 0)],
                    ofItemAtPath: payload.path
                )
                let paddingTar = stage.appendingPathComponent("padding.tar").path
                _ = try await tool(
                    cli,
                    "/usr/bin/tar",
                    [
                        "-cf", paddingTar, "--uid", "0", "--gid", "0", "--uname", "", "--gname", "",
                        "-C", stage.appendingPathComponent("padding").path,
                        "app/e2e-upload-padding.bin",
                    ]
                )
                let raw = stage.appendingPathComponent("merged.tar").path
                _ = try await tool(
                    cli,
                    "/usr/bin/tar",
                    ["-cf", raw] + archives + ["@" + paddingTar]
                )
                let compressed = try await compressLayer(cli, directory: stage.path)
                let digests = try AppsFixtureFiles.withDirectory(cli, path: stage.path) { files in
                    (
                        try AppsOCIFixture.digest(files, path: "merged.tar"),
                        try AppsOCIFixture.digest(files, path: "merged.tar.gz")
                    )
                }
                try FileManager.default.moveItem(
                    atPath: compressed,
                    toPath: layout.appendingPathComponent(blob(digests.1.digest)).path
                )
                var config = source.3
                guard var rootfs = config["rootfs"] as? [String: Any] else {
                    throw Failure.invalidInput
                }
                rootfs["diff_ids"] = [digests.0.digest]
                config["rootfs"] = rootfs
                config["history"] = [["created_by": "E2E upload duration fixture"]]
                let manifest = try AppsFixtureFiles.withDirectory(cli, path: layout.path) { files in
                    var manifest = source.2
                    manifest["config"] = try store(
                        files,
                        value: config,
                        media: "application/vnd.oci.image.config.v1+json"
                    )
                    manifest["layers"] = [
                        [
                            "digest": digests.1.digest, "size": digests.1.size,
                            "mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
                        ]
                    ]
                    var index = source.1
                    var descriptor = try store(
                        files,
                        value: manifest,
                        media: "application/vnd.oci.image.manifest.v1+json"
                    )
                    if let original = (index["manifests"] as? [[String: Any]])?.first {
                        descriptor = original.merging(descriptor) { _, new in new }
                    }
                    index["manifests"] = [descriptor]
                    try files.write(
                        JSONSerialization.data(withJSONObject: index, options: [.sortedKeys]),
                        to: "index.json"
                    )
                    try files.write(source.4, to: "oci-layout")
                    return try AppsOCIFixture.arm64Image(files)
                }
                try FileManager.default.removeItem(
                    at: layout.appendingPathComponent("descriptor.json")
                )
                let manifestDescriptor = try AppsFixtureFiles.withDirectory(cli, path: layout.path)
                {
                    try AppsOCIFixture.digest($0, path: blob(manifest.digest))
                }
                try Task.checkCancellation()
                try beforePublication?()
                // Atomic no-replace publication also rejects an output created during staging.
                guard
                    renameatx_np(AT_FDCWD, layout.path, AT_FDCWD, final.path, UInt32(RENAME_EXCL))
                        == 0
                else {
                    if errno == EEXIST { throw Failure.outputExists }
                    throw Failure.publicationFailed
                }
                value = Result(
                    layout: final.path,
                    manifest: manifestDescriptor,
                    largeLayer: digests.1,
                    paddingBytes: bytes,
                    paddingDigest: paddingDigest
                )
            } catch { primary = error }
            do { try FileManager.default.removeItem(at: stage) } catch {
                throw CleanupFailure(primary: primary, cleanup: error)
            }
            if let primary { throw primary }
            guard let value else { throw Failure.invalidInput }
            return value
        #else
            throw Failure.unsupportedTools
        #endif
    }

    private static func blob(_ digest: String) -> String { "blobs/sha256/" + digest.dropFirst(7) }

    private static func object(_ data: Data) throws -> [String: Any] {
        guard let value = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            throw Failure.invalidInput
        }
        return value
    }

    private static func store(
        _ files: AppsFixtureFiles.Directory,
        value: [String: Any],
        media: String
    ) throws -> [String: Any] {
        let data = try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys])
        try files.write(data, to: "descriptor.json")
        let digest = try AppsOCIFixture.digest(files, path: "descriptor.json")
        try files.write(data, to: blob(digest.digest))
        return ["mediaType": media, "digest": digest.digest, "size": digest.size]
    }

    /// gzip owns its output in the private staging directory. Keep the raw tar
    /// for the independent uncompressed diff ID; no shell or binary stdout.
    static func compressLayer(_ cli: WendyE2ESession, directory: String) async throws -> String {
        let raw = URL(fileURLWithPath: directory).appendingPathComponent("merged.tar").path
        _ = try await tool(cli, "/usr/bin/gzip", ["-n", "-1", "-k", raw])
        return raw + ".gz"
    }

    private static func tool(
        _ cli: WendyE2ESession,
        _ executable: String,
        _ arguments: [String]
    ) async throws -> String {
        #if os(macOS) || os(Linux)
            return try await cli.withProcess(
                executable: executable,
                arguments: arguments,
                timeoutSeconds: 120,
                transcriptLimit: 2 * 1_048_576
            ) { process in
                let status = try await process.wait(deadline: .now.advanced(by: .seconds(130)))
                guard !status.timedOut else { throw Failure.toolTimedOut }
                guard status.signal == 0 else { throw Failure.toolTerminated }
                guard status.isSuccess else { throw Failure.toolFailed }
                return String(decoding: try await process.stdoutSnapshot(), as: UTF8.self)
            }
        #else
            throw Failure.unsupportedTools
        #endif
    }
}
