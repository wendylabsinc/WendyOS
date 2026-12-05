import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if canImport(Crypto)
    import Crypto
#endif

/// The tutorial caches one explicitly selected manifest. The state file describes
/// which layer the source edit is permitted to replace.
enum NativeTutorialImage {
    struct Descriptor: Decodable {
        let digest: String
        let size: Int
    }
    struct Manifest: Decodable {
        let config: Descriptor
        let layers: [Descriptor]
    }
    private struct Index: Decodable {
        struct Row: Decodable {
            struct Platform: Decodable { let os, architecture: String? }
            let digest: String
            let size: Int
            let platform: Platform?
        }
        let manifests: [Row]
    }
    private struct State: Decodable {
        let deps_hash, manifest_digest: String
        let app_layer_positions: [Int]
        let app_layer_digests: [String]
    }
    struct Layout {
        let manifest, depsHash, appLayer: String
        let dependencies: [String]
        let runtimeConfig: Data
    }

    static func require(_ condition: Bool, _ message: String) throws {
        if !condition { throw AppTerminalError(message) }
    }

    static func digest(_ data: Data) throws -> String {
        #if canImport(Crypto)
            return "sha256:" + SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    static func strictJSON(_ bytes: Data) throws -> Data {
        guard FixtureJSONSyntax.problem(in: bytes) == nil else {
            throw AppTerminalError("Expected strict UTF-8 tutorial JSON")
        }
        return bytes
    }

    static func manifest(_ bytes: Data) throws -> Manifest {
        try JSONDecoder().decode(Manifest.self, from: strictJSON(bytes))
    }

    static func requireDigest(_ value: String) throws {
        try require(
            value.hasPrefix("sha256:") && value.utf8.count == 71
                && value.utf8.dropFirst(7).allSatisfy {
                    (48...57).contains($0) || (97...102).contains($0)
                },
            "Expected a lowercase SHA-256 descriptor"
        )
    }

    static func check(_ data: Data, descriptor: Descriptor) throws {
        try requireDigest(descriptor.digest)
        try require(
            data.count == descriptor.size && (try digest(data)) == descriptor.digest,
            "OCI descriptor size or content digest differs"
        )
    }

    struct Configuration {
        let diffIDs: [String]
        let fields: [String: Any]

        init(_ data: Data) throws {
            guard
                let image = try JSONSerialization.jsonObject(with: strictJSON(data))
                    as? [String: Any],
                let fields = image["config"] as? [String: Any],
                let root = image["rootfs"] as? [String: Any],
                let ids = root["diff_ids"] as? [String], !ids.isEmpty
            else {
                throw AppTerminalError(
                    "Image lacks its runtime configuration or filesystem diff IDs"
                )
            }
            self.fields = fields
            self.diffIDs = ids
        }

        func declaredHealthcheck() throws -> Bool {
            let expected: [String: Any] = [
                "Test": [
                    "CMD", "python", "-c",
                    "import urllib.request; urllib.request.urlopen('http://localhost:8000/health')",
                ],
                "Interval": 30_000_000_000, "Timeout": 3_000_000_000, "StartPeriod": 5_000_000_000,
                "Retries": 3,
            ]
            guard let health = fields["Healthcheck"] as? [String: Any] else { return false }
            return try JSONSerialization.data(
                withJSONObject: health.filter { expected[$0.key] != nil },
                options: .sortedKeys
            )
                == JSONSerialization.data(withJSONObject: expected, options: .sortedKeys)
        }

        func comparable(recipeEdit: Bool) throws -> Data {
            guard fields["User"] as? String == "65532", fields["WorkingDir"] as? String == "/app",
                fields["Cmd"] as? [String] == ["python", "app.py"],
                let env = fields["Env"] as? [String]
            else {
                throw AppTerminalError(
                    "Unexpected Stagefile runtime user, working directory, command or environment"
                )
            }
            let revision = recipeEdit ? ["LESSON_REVISION=2"] : []
            try require(
                env.filter { $0.hasPrefix("PYTHONUNBUFFERED=") } == ["PYTHONUNBUFFERED=1"]
                    && env.filter { $0.hasPrefix("LESSON_REVISION=") } == revision,
                "Declared tutorial environment differs"
            )
            var stable = fields
            stable["Env"] = env.filter { !revision.contains($0) }
            return try JSONSerialization.data(withJSONObject: stable, options: .sortedKeys)
        }
    }

    struct Cached {
        let layout: Layout
        let diffIDs: [String]
        let appBytes: Data
    }

    static func cached(_ files: AppsFixtureFiles.Directory) throws -> Cached {
        let decode = JSONDecoder()
        let state = try decode.decode(State.self, from: strictJSON(files.read("state.json")))
        try requireDigest(state.deps_hash)
        let index = try decode.decode(Index.self, from: strictJSON(files.read("index.json")))
        let matches = index.manifests.filter {
            $0.platform?.os == "linux" && $0.platform?.architecture == "arm64"
        }
        guard matches.count == 1, let row = matches.first, row.digest == state.manifest_digest
        else {
            throw AppTerminalError("Expected one indexed Linux ARM64 manifest matching state.json")
        }
        func blob(_ descriptor: Descriptor) throws -> Data {
            try requireDigest(descriptor.digest)
            let data = try files.read(
                "blobs/sha256/" + String(descriptor.digest.dropFirst(7)),
                limit: 16 << 20
            )
            try check(data, descriptor: descriptor)
            return data
        }
        let manifest = try Self.manifest(blob(.init(digest: row.digest, size: row.size)))
        guard manifest.layers.count > 1, let app = manifest.layers.last,
            state.app_layer_positions == [manifest.layers.count - 1],
            state.app_layer_digests == [app.digest]
        else {
            throw AppTerminalError("Tutorial state must name exactly the final application layer")
        }
        let config = try Configuration(blob(manifest.config))
        try require(
            config.diffIDs.count == manifest.layers.count,
            "Unexpected number of filesystem diff IDs"
        )
        try require(
            try config.declaredHealthcheck(),
            "Controller image lost the declared healthcheck"
        )
        let layout = try Layout(
            manifest: row.digest,
            depsHash: state.deps_hash,
            appLayer: app.digest,
            dependencies: manifest.layers.dropLast().map(\.digest),
            runtimeConfig: config.comparable(recipeEdit: false)
        )
        return try Cached(layout: layout, diffIDs: config.diffIDs, appBytes: blob(app))
    }
}
