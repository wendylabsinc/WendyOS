import Foundation
import WendyE2ETesting

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
    import CoreFoundation
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

enum FirstAppWorkspace {
    static func local(_ cli: WendyE2ESession) -> Bool {
        #if os(macOS) || os(Linux)
            cli.machine.isLocal && cli.machine.os == .current
        #else
            false
        #endif
    }

    /// The harness materializes and, when requested, resets HOME on the first command.
    static func withRoot<Result>(
        _ cli: WendyE2ESession,
        _ body: (AppsFixtureFiles.Directory, URL) throws -> Result
    ) async throws -> Result {
        guard local(cli), let home = cli.env["HOME"], let work = cli.workingDirectory,
            work == home + "/work"
        else { throw AppTerminalError("Expected the local CLI scenario workspace") }
        try await cli.sh(":")
        return try AppsFixtureFiles.withDirectory(cli, path: home) { root in
            try root.subdirectory("work") { try body($0, URL(fileURLWithPath: work)) }
        }
    }

    static func read(_ cli: WendyE2ESession, path: String) async throws -> String {
        if local(cli) {
            return try await withRoot(cli) { files, _ in
                guard let text = String(data: try files.read(path, limit: Int.max), encoding: .utf8)
                else {
                    throw AppTerminalError("Expected UTF-8 project text")
                }
                return text
            }
        }
        return try await LocalCLIAssertions.read(cli, path: path)
    }

    static func write(_ cli: WendyE2ESession, path: String, text: String) async throws {
        if local(cli) {
            try await withRoot(cli) { files, _ in
                try files.overwrite(Data(text.utf8), to: path)
            }
        } else {
            try await LocalCLIAssertions.write(cli, path: path, text: text)
        }
    }

    enum Change {
        case directory(String, allowExisting: Bool = false)
        case text(String, String)
        case bytes(String, Data)
        case copy(String, to: String)
        case mode(String, Int)
        case link(String, to: String)
        case remove(String)
    }

    /// Keep a remote or Windows session's existing fixture program on that machine.
    static func change(_ cli: WendyE2ESession, _ changes: [Change], legacy: String) async throws {
        if local(cli) {
            #if os(macOS) || os(Linux)
                try await withRoot(cli) { files, url in
                    for change in changes {
                        switch change {
                        case .directory(let name, let allowExisting):
                            try files.makeDirectory(name, allowExisting: allowExisting)
                        case .text(let name, let text):
                            try files.overwrite(Data(text.utf8), to: name)
                        case .bytes(let name, let bytes):
                            try files.overwrite(bytes, to: name)
                        case .copy(let name, let destination):
                            try files.overwrite(files.read(name), to: destination)
                        case .mode(let name, let mode):
                            try atRoot(url, name: name) { parent in
                                let fd = openat(
                                    parent,
                                    name,
                                    O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC
                                )
                                guard fd >= 0 else { throw failure() }
                                defer { _ = close(fd) }
                                var info = stat()
                                guard fstat(fd, &info) == 0,
                                    isRegular(info.st_mode),
                                    info.st_nlink == 1,
                                    fchmod(fd, mode_t(mode)) == 0
                                else {
                                    throw AppTerminalError("Cannot set mode of owned fixture file")
                                }
                            }
                        case .link(let name, let target):
                            try atRoot(url, name: name) { parent in
                                guard symlinkat(target, parent, name) == 0 else { throw failure() }
                            }
                        case .remove(let name):
                            try atRoot(url, name: name) { parent in
                                guard unlinkat(parent, name, 0) == 0 else { throw failure() }
                            }
                        }
                    }
                }
                return
            #endif
        }
        let result = try await FirstAppFixture.python(cli, legacy)
        try result.requireSuccess()
    }

    #if os(macOS) || os(Linux)
        private static func atRoot(_ url: URL, name: String, _ body: (Int32) throws -> Void) throws
        {
            guard !name.isEmpty, !name.contains("/"), name != ".", name != "..",
                !name.utf8.contains(0)
            else {
                throw AppTerminalError("Expected direct project entry")
            }
            let parent = open(url.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard parent >= 0 else { throw failure() }
            defer { _ = close(parent) }
            try body(parent)
        }

        private static func isRegular(_ mode: mode_t) -> Bool {
            #if os(Linux)
                mode & mode_t(Glibc.S_IFMT) == mode_t(Glibc.S_IFREG)
            #else
                mode & mode_t(Darwin.S_IFMT) == mode_t(Darwin.S_IFREG)
            #endif
        }

        static func regularMode(_ cli: WendyE2ESession, name: String) async throws -> Int {
            try await withRoot(cli) { _, url in
                var info = stat()
                try atRoot(url, name: name) { fd in
                    guard fstatat(fd, name, &info, AT_SYMLINK_NOFOLLOW) == 0,
                        isRegular(info.st_mode)
                    else {
                        throw AppTerminalError("Expected regular workspace file")
                    }
                }
                return Int(info.st_mode & 0o7777)
            }
        }
    #endif

    #if os(macOS) || os(Linux)
        struct Entry {
            let path: String
            let mode: Int
            let value: [String]
        }

        static func snapshot(_ cli: WendyE2ESession) async throws -> String {
            try await withRoot(cli) { files, url in
                let fd = open(url.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
                guard fd >= 0 else { throw failure() }
                var entries = [Entry]()
                try visit(fd, files: files, prefix: "", into: &entries)
                // Use an ordered list rather than a Swift String-keyed dictionary so canonically
                // equivalent but byte-distinct POSIX filenames retain independent entries.
                let rows = try entries.sorted {
                    $0.path.utf8.lexicographicallyPrecedes($1.path.utf8)
                }.map { entry in
                    let key = try JSONSerialization.data(
                        withJSONObject: entry.path,
                        options: [.fragmentsAllowed, .withoutEscapingSlashes]
                    )
                    let value = try JSONSerialization.data(
                        withJSONObject: [entry.mode, entry.value],
                        options: [.withoutEscapingSlashes]
                    )
                    return String(decoding: key, as: UTF8.self) + ":"
                        + String(decoding: value, as: UTF8.self)
                }
                let json = "{" + rows.joined(separator: ",") + "}\n"
                // String equality normalizes equivalent Unicode spellings. Escape UTF-16
                // code units so the snapshot compares literal POSIX names and link targets.
                var ascii = ""
                for unit in json.utf16 {
                    if unit < 128 {
                        ascii.append(Character(Unicode.Scalar(UInt8(unit))))
                    } else {
                        ascii += String(format: "\\u%04x", unit)
                    }
                }
                return ascii
            }
        }

        private static func failure() -> POSIXError { POSIXError(.init(rawValue: errno) ?? .EIO) }

        /// fdopendir takes ownership. Never traverse a symlink, including directory links.
        private static func visit(
            _ fd: Int32,
            files: AppsFixtureFiles.Directory,
            prefix: String,
            into entries: inout [Entry]
        ) throws {
            guard let cursor = fdopendir(fd) else {
                let error = failure()
                _ = close(fd)
                throw error
            }
            defer { _ = closedir(cursor) }
            while true {
                errno = 0
                guard let item = readdir(cursor) else {
                    if errno != 0 { throw failure() }
                    return
                }
                var nameField = item.pointee.d_name
                let capacity = MemoryLayout.size(ofValue: nameField)
                let name = withUnsafePointer(to: &nameField) { ptr in
                    ptr.withMemoryRebound(to: CChar.self, capacity: capacity) {
                        String(validatingCString: $0)
                    }
                }
                guard let name else { throw AppTerminalError("Non-UTF-8 workspace name") }
                if name == "." || name == ".." { continue }
                let path = prefix + name
                var info = stat()
                guard fstatat(fd, name, &info, AT_SYMLINK_NOFOLLOW) == 0 else { throw failure() }
                let value: [String]
                switch info.st_mode & S_IFMT {
                case S_IFDIR:
                    value = ["directory"]
                    try files.subdirectory(name) { nested in
                        let child = openat(
                            fd,
                            name,
                            O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
                        )
                        guard child >= 0 else { throw failure() }
                        try visit(child, files: nested, prefix: path + "/", into: &entries)
                    }
                case S_IFLNK:
                    var buffer = [CChar](repeating: 0, count: max(256, Int(info.st_size) + 1))
                    while true {
                        let count = readlinkat(fd, name, &buffer, buffer.count)
                        guard count >= 0 else { throw failure() }
                        if count < buffer.count {
                            guard
                                let target = String(
                                    bytes: buffer.prefix(count).map(UInt8.init(bitPattern:)),
                                    encoding: .utf8
                                )
                            else { throw AppTerminalError("Non-UTF-8 workspace symlink target") }
                            value = ["link", target]
                            break
                        }
                        buffer += Array(repeating: 0, count: buffer.count)
                    }
                case S_IFREG:
                    let digest = try files.sha256(name, limit: Int64.max)
                    guard digest.size == info.st_size else {
                        throw AppTerminalError("Workspace file changed during snapshot")
                    }
                    value = ["file", digest.hex]
                default: throw AppTerminalError("Unexpected special file in project workspace")
                }
                var after = stat()
                guard fstatat(fd, name, &after, AT_SYMLINK_NOFOLLOW) == 0,
                    after.st_ino == info.st_ino, after.st_dev == info.st_dev,
                    after.st_mode == info.st_mode
                else { throw AppTerminalError("Workspace entry changed during snapshot") }
                entries.append(Entry(path: path, mode: Int(info.st_mode & 0o7777), value: value))
            }
        }
    #endif
}
