import Foundation
import WendyE2ETesting

#if canImport(Darwin)
    import Darwin
#elseif canImport(Glibc)
    import Glibc
    import CoreFoundation
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

/// Files owned by a local Apps session. Content operations never follow a
/// fixture symlink or block on a FIFO. Metadata-only predicates match test -f.
/// Content never appears in error diagnostics.
enum AppsFixtureFiles {
    enum Failure: Error, Equatable {
        case unsupportedSession, unsafePath, notRegular, tooLarge, io, invalidJSON, invalidSource,
            alreadyExists
    }

    #if os(macOS) || os(Linux)
        static func isRegular(_ mode: mode_t) -> Bool {
            #if os(Linux)
                mode & mode_t(Glibc.S_IFMT) == mode_t(Glibc.S_IFREG)
            #else
                mode & mode_t(Darwin.S_IFMT) == mode_t(Darwin.S_IFREG)
            #endif
        }

        static func withRoot<Result>(
            _ cli: WendyE2ESession,
            _ body: (Directory) throws -> Result
        ) throws -> Result {
            guard cli.machine.isLocal, cli.machine.os != .windows,
                let path = cli.workingDirectory, path.hasPrefix("/"), !path.utf8.contains(0)
            else { throw Failure.unsupportedSession }
            let fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else { throw Failure.unsafePath }
            defer { _ = close(fd) }
            return try body(Directory(fd: fd))
        }

        /// Explicit local fixture input/output directory, never native account data.
        static func withDirectory<Result>(
            _ cli: WendyE2ESession,
            path: String,
            _ body: (Directory) throws -> Result
        ) throws -> Result {
            guard cli.machine.isLocal, path.hasPrefix("/"), !path.utf8.contains(0) else {
                throw Failure.unsupportedSession
            }
            let fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else { throw Failure.unsafePath }
            defer { _ = close(fd) }
            return try body(Directory(fd: fd))
        }

        static func withCacheRoot<Result>(
            _ cli: WendyE2ESession,
            _ body: (Directory) throws -> Result
        ) throws -> Result {
            guard cli.machine.isLocal, cli.machine.os != .windows,
                let home = cli.env["HOME"], home.hasPrefix("/"), !home.utf8.contains(0),
                cli.wendyCacheDirectory.hasPrefix(home + "/")
            else { throw Failure.unsupportedSession }
            let fd = open(home, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else { throw Failure.unsafePath }
            defer { _ = close(fd) }
            let path = String(cli.wendyCacheDirectory.dropFirst(home.count + 1))
            return try Directory(fd: fd).subdirectory(path, body)
        }

        struct Directory {
            fileprivate let fd: Int32

            /// Preserve an existing regular marker's bytes; never block on a FIFO.
            func ensureRegularFile(_ path: String) throws {
                try parent(of: path) { directory, name in
                    let file = openat(
                        directory,
                        name,
                        O_WRONLY | O_CREAT | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC,
                        mode_t(0o600)
                    )
                    guard file >= 0 else { throw Failure.unsafePath }
                    defer { _ = close(file) }
                    var info = stat()
                    guard fstat(file, &info) == 0 else { throw Failure.io }
                    guard AppsFixtureFiles.isRegular(info.st_mode) else {
                        throw Failure.notRegular
                    }
                }
            }

            /// Create one owned directory, accepting an existing actual directory only.
            func makeDirectory(_ path: String, allowExisting: Bool = true) throws {
                try parent(of: path) { directory, name in
                    if mkdirat(directory, name, 0o700) != 0 {
                        guard errno == EEXIST else { throw Failure.io }
                        guard allowExisting else { throw Failure.alreadyExists }
                    }
                    let child = openat(
                        directory,
                        name,
                        O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
                    )
                    guard child >= 0 else { throw Failure.unsafePath }
                    _ = close(child)
                }
            }

            /// Do not replace an existing plugin or accept a link to a different tool.
            func requireSymbolicLink(_ path: String, to target: String) throws {
                guard target.hasPrefix("/"), !target.utf8.contains(0), target.utf8.count < 4096
                else {
                    throw Failure.unsafePath
                }
                try parent(of: path) { directory, name in
                    if symlinkat(target, directory, name) == 0 { return }
                    guard errno == EEXIST else { throw Failure.io }
                    var bytes = [UInt8](repeating: 0, count: 4096)
                    let count = readlinkat(directory, name, &bytes, bytes.count)
                    guard count >= 0, count < bytes.count,
                        Array(bytes.prefix(count)) == Array(target.utf8)
                    else { throw Failure.unsafePath }
                }
            }

            func read(_ path: String, limit: Int = 1_048_576) throws -> Data {
                var data = Data()
                _ = try chunks(path, limit: Int64(limit)) { data.append($0) }
                return data
            }

            /// An optional hint may be absent or unreadable; unsafe content paths
            /// and nonregular streams still fail instead of hanging or following links.
            func readIfPresent(
                _ path: String,
                limit: Int = 1_048_576,
                ignoreUnreadable: Bool = false
            ) throws -> Data? {
                var data = Data()
                let count = try readChunks(
                    path,
                    limit: Int64(limit),
                    optional: true,
                    ignoreUnreadable: ignoreUnreadable
                ) { data.append($0) }
                return count == nil ? nil : data
            }

            /// Metadata only: follow a final link as POSIX test -f does, never
            /// read its target. Parent traversal keeps the existing scope checks.
            func regularFileExists(_ path: String) throws -> Bool {
                try parent(of: path) { directory, name in
                    var info = stat()
                    return fstatat(directory, name, &info, 0) == 0
                        && AppsFixtureFiles.isRegular(info.st_mode)
                }
            }

            /// Match printf redirection, including missing-file creation and
            /// existing write permissions; do not silently replace a readonly file.
            func overwrite(_ data: Data, to path: String, limit: Int = 1_048_576) throws {
                try writeDirect(data, to: path, append: false, limit: limit)
            }

            func append(_ data: Data, to path: String, limit: Int = 1_048_576) throws {
                try writeDirect(data, to: path, append: true, limit: limit)
            }

            private func writeDirect(_ data: Data, to path: String, append: Bool, limit: Int) throws
            {
                guard limit >= 0, data.count <= limit else { throw Failure.tooLarge }
                try parent(of: path) { directory, name in
                    let file = openat(
                        directory,
                        name,
                        O_WRONLY | O_CREAT | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC
                            | (append ? O_APPEND : 0),
                        mode_t(0o600)
                    )
                    guard file >= 0 else { throw Failure.unsafePath }
                    defer { _ = close(file) }
                    var info = stat()
                    guard fstat(file, &info) == 0 else { throw Failure.io }
                    guard AppsFixtureFiles.isRegular(info.st_mode) else {
                        throw Failure.notRegular
                    }
                    if append {
                        guard info.st_size >= 0, info.st_size <= Int64(limit - data.count) else {
                            throw Failure.tooLarge
                        }
                    } else {
                        guard ftruncate(file, 0) == 0 else { throw Failure.io }
                    }
                    try FileHandle(fileDescriptor: file, closeOnDealloc: false).write(
                        contentsOf: data
                    )
                }
            }

            /// Stream exact bytes from a regular descriptor, with a fixed memory
            /// budget and cancellation between reads. No digest implementation here.
            @discardableResult
            func chunks(
                _ path: String,
                limit: Int64,
                consume: (Data) throws -> Void
            ) throws -> Int64 {
                guard let count = try readChunks(path, limit: limit, consume: consume) else {
                    throw Failure.io
                }
                return count
            }

            private func readChunks(
                _ path: String,
                limit: Int64,
                optional: Bool = false,
                ignoreUnreadable: Bool = false,
                consume: (Data) throws -> Void
            ) throws -> Int64? {
                try parent(of: path) { directory, name in
                    let file = openat(
                        directory,
                        name,
                        O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC
                    )
                    guard file >= 0 else {
                        if optional && errno == ENOENT { return nil }
                        if ignoreUnreadable && (errno == EACCES || errno == EPERM) { return nil }
                        throw Failure.unsafePath
                    }
                    defer { _ = close(file) }
                    var before = stat()
                    guard fstat(file, &before) == 0 else { throw Failure.io }
                    guard AppsFixtureFiles.isRegular(before.st_mode) else {
                        throw Failure.notRegular
                    }
                    guard limit >= 0, before.st_size >= 0, before.st_size <= limit else {
                        throw Failure.tooLarge
                    }
                    let handle = FileHandle(fileDescriptor: file, closeOnDealloc: false)
                    var count: Int64 = 0
                    while let chunk = try handle.read(upToCount: 65_536), !chunk.isEmpty {
                        try Task.checkCancellation()
                        guard Int64(chunk.count) <= limit - count else { throw Failure.tooLarge }
                        count += Int64(chunk.count)
                        try consume(chunk)
                    }
                    var after = stat()
                    guard fstat(file, &after) == 0, before.st_size == count,
                        after.st_size == before.st_size
                    else { throw Failure.io }
                    return count
                }
            }

            func subdirectory<Result>(
                _ path: String,
                _ body: (Directory) throws -> Result
            ) throws -> Result {
                try parent(of: path + "/.apps-directory") { directory, _ in
                    try body(Directory(fd: directory))
                }
            }

            func validateDestination(_ path: String) throws {
                try parent(of: path) { directory, name in
                    var info = stat()
                    if fstatat(directory, name, &info, AT_SYMLINK_NOFOLLOW) == 0 {
                        guard AppsFixtureFiles.isRegular(info.st_mode) else {
                            throw Failure.notRegular
                        }
                    } else if errno != ENOENT {
                        throw Failure.io
                    }
                }
            }

            func write(_ data: Data, to path: String) throws {
                guard data.count <= 1_048_576 else { throw Failure.tooLarge }
                try writeFile(to: path, limit: 1_048_576) { try $0.write(contentsOf: data) }
            }

            /// Stream into a sibling temporary; a failed producer leaves the destination intact.
            func writeFile(
                to path: String,
                limit: Int64,
                _ produce: (FileHandle) throws -> Void
            ) throws {
                try validateDestination(path)
                try parent(of: path) { directory, name in
                    let temporary = ".apps-fixture-" + UUID().uuidString
                    let file = openat(
                        directory,
                        temporary,
                        O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC,
                        mode_t(0o600)
                    )
                    guard file >= 0 else { throw Failure.io }
                    defer {
                        _ = close(file)
                        _ = unlinkat(directory, temporary, 0)
                    }
                    try produce(FileHandle(fileDescriptor: file, closeOnDealloc: false))
                    var info = stat()
                    guard fstat(file, &info) == 0 else { throw Failure.io }
                    guard limit >= 0, info.st_size >= 0, info.st_size <= limit else {
                        throw Failure.tooLarge
                    }
                    guard renameat(directory, temporary, directory, name) == 0 else {
                        throw Failure.io
                    }
                }
            }

            private func parent<Result>(
                of path: String,
                _ body: (Int32, String) throws -> Result
            ) throws -> Result {
                let parts = path.split(separator: "/", omittingEmptySubsequences: false).map(
                    String.init
                )
                guard !path.hasPrefix("/"), !path.utf8.contains(0),
                    !parts.isEmpty, parts.allSatisfy({ !$0.isEmpty && $0 != ".." })
                else { throw Failure.unsafePath }
                var directory = fd
                var opened: [Int32] = []
                defer { for file in opened.reversed() { _ = close(file) } }
                for part in parts.dropLast() where part != "." {
                    let next = openat(
                        directory,
                        part,
                        O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
                    )
                    guard next >= 0 else { throw Failure.unsafePath }
                    opened.append(next)
                    directory = next
                }
                guard let name = parts.last, name != "." else { throw Failure.unsafePath }
                return try body(directory, name)
            }
        }
    #else
        static func withRoot<Result>(
            _ cli: WendyE2ESession,
            _ body: (Directory) throws -> Result
        ) throws -> Result {
            throw Failure.unsupportedSession
        }

        static func withDirectory<Result>(
            _ cli: WendyE2ESession,
            path: String,
            _ body: (Directory) throws -> Result
        ) throws -> Result { throw Failure.unsupportedSession }

        static func withCacheRoot<Result>(
            _ cli: WendyE2ESession,
            _ body: (Directory) throws -> Result
        ) throws -> Result { throw Failure.unsupportedSession }

        struct Directory {
            func readIfPresent(
                _ path: String,
                limit: Int = 1_048_576,
                ignoreUnreadable: Bool = false
            ) throws -> Data? { throw Failure.unsupportedSession }
            func regularFileExists(_ path: String) throws -> Bool {
                throw Failure.unsupportedSession
            }
            func overwrite(_ data: Data, to path: String, limit: Int = 1_048_576) throws {
                throw Failure.unsupportedSession
            }
            func append(_ data: Data, to path: String, limit: Int = 1_048_576) throws {
                throw Failure.unsupportedSession
            }
            func ensureRegularFile(_ path: String) throws { throw Failure.unsupportedSession }

            func makeDirectory(_ path: String, allowExisting: Bool = true) throws {
                throw Failure.unsupportedSession
            }

            func subdirectory<Result>(
                _ path: String,
                _ body: (Directory) throws -> Result
            ) throws -> Result { throw Failure.unsupportedSession }

            func requireSymbolicLink(_ path: String, to target: String) throws {
                throw Failure.unsupportedSession
            }

            func chunks(
                _ path: String,
                limit: Int64,
                consume: (Data) throws -> Void
            ) throws -> Int64 {
                throw Failure.unsupportedSession
            }

            func read(_ path: String, limit: Int = 1_048_576) throws -> Data {
                throw Failure.unsupportedSession
            }

            func writeFile(
                to path: String,
                limit: Int64,
                _ produce: (FileHandle) throws -> Void
            ) throws {
                throw Failure.unsupportedSession
            }

            func validateDestination(_ path: String) throws { throw Failure.unsupportedSession }

            func write(_ data: Data, to path: String) throws { throw Failure.unsupportedSession }
        }
    #endif
}
