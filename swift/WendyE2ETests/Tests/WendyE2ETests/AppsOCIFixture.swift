import Foundation
import WendyE2ETesting

#if canImport(Crypto)
    import Crypto
#endif

/// Read-only verification of the on-disk cached OCI graph. Docker inspection,
/// daemon diff IDs and running containers are deliberately outside this fixture.
enum AppsOCIFixture {
    enum Failure: Error, Equatable {
        case invalidLayout, invalidDescriptor, sizeMismatch, digestMismatch, noARM64Image,
            ambiguousARM64Image
    }

    struct Layer: Codable, Equatable, Sendable {
        let digest: String
        let size: Int64
    }

    struct Image: Sendable {
        let digest: String
        let configDigest: String
        let layers: [Layer]
    }

    private struct Descriptor: Decodable {
        let digest: String
        let size: Int64
    }
    private struct Index: Decodable {
        let schemaVersion: Int
        let manifests: [Descriptor]
    }
    private struct Node: Decodable {
        let schemaVersion: Int
        let manifests: [Descriptor]?
        let config: Descriptor?
        let layers: [Descriptor]?
    }
    private struct Configuration: Decodable {
        let architecture: String
        let os: String
    }

    static func cachedARM64Image(_ cli: WendyE2ESession, app: String) throws -> Image {
        #if canImport(Crypto)
            return try AppsFixtureFiles.withCacheRoot(cli) { files in
                try arm64Image(files, root: "ocilayout/\(app)-linux_arm64")
            }
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    static func arm64Image(_ files: AppsFixtureFiles.Directory, root: String = ".") throws -> Image
    {
        #if canImport(Crypto)
            let index = try decode(Index.self, files.read(root + "/index.json"))
            guard index.schemaVersion == 2 else { throw Failure.invalidLayout }
            var matches: [String: Image] = [:]
            var remainingNodes = 256
            func visit(_ descriptor: Descriptor, depth: Int) throws {
                guard depth <= 16, remainingNodes > 0 else { throw Failure.invalidLayout }
                remainingNodes -= 1
                let data = try blob(files, root: root, descriptor: descriptor, capture: true)
                let node = try decode(Node.self, data)
                guard node.schemaVersion == 2 else { throw Failure.invalidLayout }
                if let children = node.manifests {
                    for child in children { try visit(child, depth: depth + 1) }
                } else if let config = node.config, let layers = node.layers {
                    let configuration = try decode(
                        Configuration.self,
                        blob(files, root: root, descriptor: config, capture: true)
                    )
                    guard configuration.architecture == "arm64", configuration.os == "linux"
                    else { return }
                    for layer in layers {
                        _ = try blob(files, root: root, descriptor: layer, capture: false)
                    }
                    matches[descriptor.digest] = Image(
                        digest: descriptor.digest,
                        configDigest: config.digest,
                        layers: layers.map { Layer(digest: $0.digest, size: $0.size) }
                    )
                } else {
                    throw Failure.invalidLayout
                }
            }
            for descriptor in index.manifests { try visit(descriptor, depth: 0) }
            guard !matches.isEmpty else { throw Failure.noARM64Image }
            guard matches.count == 1, let image = matches.values.first else {
                throw Failure.ambiguousARM64Image
            }
            return image
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    static func digest(_ files: AppsFixtureFiles.Directory, path: String) throws -> Layer {
        #if canImport(Crypto)
            var hasher = SHA256()
            let size = try files.chunks(path, limit: 1_073_741_824) { hasher.update(data: $0) }
            return Layer(
                digest: "sha256:" + hasher.finalize().map { String(format: "%02x", $0) }.joined(),
                size: size
            )
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    #if canImport(Crypto)
        private static func blob(
            _ files: AppsFixtureFiles.Directory,
            root: String,
            descriptor: Descriptor,
            capture: Bool
        ) throws -> Data {
            let parts = descriptor.digest.split(separator: ":", omittingEmptySubsequences: false)
            guard parts.count == 2, parts[0] == "sha256", parts[1].utf8.count == 64,
                parts[1].utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }),
                descriptor.size >= 0
            else { throw Failure.invalidDescriptor }
            let path = root + "/blobs/sha256/" + parts[1]
            // JSON nodes are bounded separately; large layers are never buffered.
            let limit: Int64 = capture ? 1_048_576 : 1_073_741_824
            guard descriptor.size <= limit else { throw AppsFixtureFiles.Failure.tooLarge }
            var hasher = SHA256()
            var data = Data()
            let size = try files.chunks(path, limit: limit) { chunk in
                hasher.update(data: chunk)
                if capture { data.append(chunk) }
            }
            guard size == descriptor.size else { throw Failure.sizeMismatch }
            let actual = "sha256:" + hasher.finalize().map { String(format: "%02x", $0) }.joined()
            guard actual == descriptor.digest else { throw Failure.digestMismatch }
            return data
        }
    #endif

    private static func decode<Value: Decodable>(_ type: Value.Type, _ data: Data) throws -> Value {
        guard let value = try? JSONDecoder().decode(type, from: data) else {
            throw Failure.invalidLayout
        }
        return value
    }
}
