import Foundation

#if canImport(Crypto)
    import Crypto
#endif

/// Raw GetArtifact evidence. Legacy adapter digests are never decoded as proof.
struct AppsArtifact: Decodable, Sendable {
    static let operation = "artifact-raw"

    enum Failure: Error, Equatable {
        case invalidManifestBytes, invalidOCIManifest, reportedDigestMismatch,
            releaseDigestMismatch, unsupportedPlatform
    }

    struct Manifest: Decodable, Sendable {
        struct Blob: Decodable, Sendable {
            let plaintextDigest: String
            let ciphertextDigest: String
            let plaintextSize: String
            let ciphertextSize: String
        }
        let manifestDigest: String
        let ociManifest: String
        let aead: String
        let blobs: [Blob]
        let contentKeyId: String
    }

    struct Stored: Decodable, Sendable {
        let appReleaseId: String
        let appId: String
        let complete: Bool
        let blobCount: Int
    }

    let manifest: Manifest
    let imageName: String
    let ociManifestBytes: Data
    let computedDigest: String

    init(from decoder: any Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        manifest = try container.decode(Manifest.self, forKey: .manifest)
        imageName = try container.decode(String.self, forKey: .imageName)
        guard let bytes = Data(base64Encoded: manifest.ociManifest), !bytes.isEmpty else {
            throw Failure.invalidManifestBytes
        }
        guard String(data: bytes, encoding: .utf8) != nil,
            let image = try? JSONDecoder().decode(OCIManifest.self, from: bytes),
            image.schemaVersion == 2,
            !image.config.digest.isEmpty, image.config.size >= 0,
            image.layers.allSatisfy({ !$0.digest.isEmpty && $0.size >= 0 })
        else { throw Failure.invalidOCIManifest }
        ociManifestBytes = bytes
        #if canImport(Crypto)
            // Hash the original decoded bytes, never a re-encoded JSON object.
            computedDigest =
                "sha256:" + SHA256.hash(data: bytes).map { String(format: "%02x", $0) }.joined()
        #else
            throw Failure.unsupportedPlatform
        #endif
        guard computedDigest == manifest.manifestDigest else {
            throw Failure.reportedDigestMismatch
        }
    }

    /// The caller supplies the independently observed release/receipt digest.
    func verifyReleaseDigest(_ digest: String) throws {
        guard computedDigest == digest, manifest.manifestDigest == digest else {
            throw Failure.releaseDigestMismatch
        }
    }

    private enum CodingKeys: String, CodingKey { case manifest, imageName }

    private struct OCIManifest: Decodable {
        struct Descriptor: Decodable {
            let digest: String
            let size: Int64
        }
        let schemaVersion: Int
        let config: Descriptor
        let layers: [Descriptor]
    }
}
