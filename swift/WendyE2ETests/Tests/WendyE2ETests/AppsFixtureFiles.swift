import Foundation
import WendyE2ETesting

#if canImport(Darwin)
    import Darwin
#elseif canImport(Glibc)
    import Glibc
#endif

/// Files owned by a local Apps session. Never follows a fixture symlink or opens
/// a FIFO as a blocking stream. Content never appears in error diagnostics.
enum AppsFixtureFiles {
    enum Failure: Error, Equatable {
        case unsupportedSession, unsafePath, notRegular, tooLarge, io, invalidJSON, invalidSource
    }

    #if os(macOS) || os(Linux)
        static func withRoot<Result>(
            _ cli: WendyE2ESession,
            _ body: (Directory) throws -> Result
        ) throws -> Result {
            guard cli.machine.isLocal, cli.machine.os != .windows,
                let path = cli.workingDirectory, path.hasPrefix("/")
            else { throw Failure.unsupportedSession }
            let fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else { throw Failure.unsafePath }
            defer { _ = close(fd) }
            return try body(Directory(fd: fd))
        }

        struct Directory {
            fileprivate let fd: Int32

            func read(_ path: String, limit: Int = 1_048_576) throws -> Data {
                try parent(of: path) { directory, name in
                    let file = openat(
                        directory,
                        name,
                        O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC
                    )
                    guard file >= 0 else { throw Failure.unsafePath }
                    defer { _ = close(file) }
                    var info = stat()
                    guard fstat(file, &info) == 0 else { throw Failure.io }
                    guard info.st_mode & mode_t(S_IFMT) == mode_t(S_IFREG) else {
                        throw Failure.notRegular
                    }
                    guard limit >= 0, info.st_size >= 0, info.st_size <= Int64(limit) else {
                        throw Failure.tooLarge
                    }
                    let handle = FileHandle(fileDescriptor: file, closeOnDealloc: false)
                    var data = Data()
                    while let chunk = try handle.read(
                        upToCount: min(65_536, limit - data.count + 1)
                    ),
                        !chunk.isEmpty
                    {
                        data.append(chunk)
                        guard data.count <= limit else { throw Failure.tooLarge }
                    }
                    return data
                }
            }

            func validateDestination(_ path: String) throws {
                try parent(of: path) { directory, name in
                    var info = stat()
                    if fstatat(directory, name, &info, AT_SYMLINK_NOFOLLOW) == 0 {
                        guard info.st_mode & mode_t(S_IFMT) == mode_t(S_IFREG) else {
                            throw Failure.notRegular
                        }
                    } else if errno != ENOENT {
                        throw Failure.io
                    }
                }
            }

            func write(_ data: Data, to path: String) throws {
                guard data.count <= 1_048_576 else { throw Failure.tooLarge }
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
                    let handle = FileHandle(fileDescriptor: file, closeOnDealloc: false)
                    try handle.write(contentsOf: data)
                    // Rename within the opened parent; neither source nor destination
                    // can redirect this operation outside the session directory.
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

        struct Directory {
            func read(_ path: String, limit: Int = 1_048_576) throws -> Data {
                throw Failure.unsupportedSession
            }

            func validateDestination(_ path: String) throws { throw Failure.unsupportedSession }

            func write(_ data: Data, to path: String) throws { throw Failure.unsupportedSession }
        }
    #endif
}
