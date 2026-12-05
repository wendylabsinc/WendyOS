import Foundation

#if canImport(Crypto)
    import Crypto
#endif

extension AppsFixtureFiles {
    struct SHA256Digest: Equatable, Sendable {
        /// Lowercase hexadecimal, without an algorithm prefix.
        let hex: String
        let size: Int64
    }
}

extension AppsFixtureFiles.Directory {
    /// Hash exact regular-file bytes within the caller's byte budget. The
    /// descriptor-scoped reader retains its path, cancellation and chunk bounds.
    func sha256(_ path: String, limit: Int64) throws -> AppsFixtureFiles.SHA256Digest {
        #if canImport(Crypto)
            var hasher = SHA256()
            let size = try chunks(path, limit: limit) { hasher.update(data: $0) }
            return AppsFixtureFiles.SHA256Digest(
                hex: hasher.finalize().map { String(format: "%02x", $0) }.joined(),
                size: size
            )
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }
}
