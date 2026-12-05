package import Foundation

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
    import CoreFoundation
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

#if canImport(Crypto)
    import Crypto
#endif

package enum WorkspaceFileError: Error, Equatable {
    case unsupportedSession, unsafePath, notRegular, tooLarge, io, invalidJSON, invalidSource,
        alreadyExists
}

#if os(macOS) || os(Linux)
    package enum WorkspaceFile {
        enum Kind { case file, directory, link, other }

        static func type(of mode: mode_t) -> Kind {
            #if os(Linux)
                let bits = mode & mode_t(Glibc.S_IFMT)
                let kinds = (mode_t(Glibc.S_IFREG), mode_t(Glibc.S_IFDIR), mode_t(Glibc.S_IFLNK))
            #else
                let bits = mode & mode_t(Darwin.S_IFMT)
                let kinds = (mode_t(Darwin.S_IFREG), mode_t(Darwin.S_IFDIR), mode_t(Darwin.S_IFLNK))
            #endif
            switch bits {
            case kinds.0: return .file
            case kinds.1: return .directory
            case kinds.2: return .link
            default: return .other
            }
        }

        package static func read(
            _ file: Int32,
            limit: Int64,
            consume: (Data) throws -> Void
        ) throws -> Int64 {
            var before = stat()
            guard fstat(file, &before) == 0 else { throw WorkspaceFileError.io }
            guard type(of: before.st_mode) == .file else {
                throw WorkspaceFileError.notRegular
            }
            guard limit >= 0, before.st_size >= 0, before.st_size <= limit else {
                throw WorkspaceFileError.tooLarge
            }
            let handle = FileHandle(fileDescriptor: file, closeOnDealloc: false)
            var count: Int64 = 0
            while let chunk = try handle.read(upToCount: 65_536), !chunk.isEmpty {
                try Task.checkCancellation()
                guard Int64(chunk.count) <= limit - count else { throw WorkspaceFileError.tooLarge }
                count += Int64(chunk.count)
                try consume(chunk)
            }
            var after = stat()
            guard fstat(file, &after) == 0, before.st_size == count,
                after.st_size == before.st_size
            else { throw WorkspaceFileError.io }
            return count
        }

        package static func sha256(
            _ read: ((Data) throws -> Void) throws -> Int64
        ) throws -> (hex: String, size: Int64) {
            var hasher = SHA256()
            let size = try read { hasher.update(data: $0) }
            return (
                hex: hasher.finalize().map { String(format: "%02x", $0) }.joined(),
                size: size
            )
        }
    }
#endif
