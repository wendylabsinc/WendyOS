import Foundation

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
    import CoreFoundation
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

package enum WorkspaceSnapshot {
    #if os(macOS) || os(Linux)
        package static func current() throws -> String {
            try withCurrent { _, work in try read(directory: work) }
        }

        /// Match the remote project-edit observer's stat of the manifest referent.
        package static func manifestMode() throws -> Int {
            try withCurrent { _, work in
                var info = stat()
                guard fstatat(work, "wendy.json", &info, 0) == 0 else { throw failure() }
                return Int(info.st_mode & 0o7777)
            }
        }

        package static func withCurrent<Result>(
            _ body: (Int32, Int32) throws -> Result
        ) throws -> Result {
            guard let home = getenv("HOME") else { throw WorkspaceFileError.unsupportedSession }
            let flags = O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
            let parent = open(home, flags)
            guard parent >= 0 else { throw failure() }
            defer { _ = close(parent) }
            let work = openat(parent, "work", flags)
            guard work >= 0 else { throw failure() }
            defer { _ = close(work) }
            var expected = stat()
            var actual = stat()
            guard fstat(work, &expected) == 0, stat(".", &actual) == 0,
                actual.st_dev == expected.st_dev, actual.st_ino == expected.st_ino
            else { throw WorkspaceFileError.unsafePath }
            return try body(parent, work)
        }

        private struct Entry {
            let path: [UInt8]
            let mode: Int
            let value: String
        }

        package static func read(directory: Int32) throws -> String {
            // Use a fresh directory description so successive snapshots start at the first entry.
            let fd = openat(directory, ".", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else { throw Self.failure() }
            var entries = [Entry]()
            try Self.visit(fd, prefix: [], into: &entries)
            // Use an ordered list rather than a Swift String-keyed dictionary so canonically
            // equivalent but byte-distinct POSIX filenames retain independent entries.
            let rows = entries.sorted { $0.path.lexicographicallyPrecedes($1.path) }.map {
                quoted($0.path) + ":[\($0.mode),\($0.value)]"
            }
            return "{" + rows.joined(separator: ",") + "}\n"
        }

        // Match the predecessor's surrogateescape for non-UTF-8 POSIX bytes. ASCII
        // JSON also preserves literal NFC/NFD spellings under Swift String equality.
        private static func quoted(_ bytes: [UInt8]) -> String {
            var json = "\""
            var index = 0
            while index < bytes.count {
                let byte = bytes[index]
                index += 1
                switch byte {
                case 34, 92:
                    json += "\\" + String(Unicode.Scalar(byte))
                case 32...126:
                    json += String(Unicode.Scalar(byte))
                case 0...31, 127:
                    json += String(format: "\\u%04x", byte)
                default:
                    let width = byte < 0xe0 ? 2 : (byte < 0xf0 ? 3 : 4)
                    let end = index - 1 + width
                    if end <= bytes.count,
                        let scalar = String(validating: bytes[(index - 1)..<end], as: UTF8.self),
                        scalar.unicodeScalars.count == 1
                    {
                        for unit in scalar.utf16 { json += String(format: "\\u%04x", unit) }
                        index = end
                    } else {
                        json += String(format: "\\udc%02x", byte)
                    }
                }
            }
            return json + "\""
        }

        private static func failure() -> POSIXError { POSIXError(.init(rawValue: errno) ?? .EIO) }

        /// fdopendir takes ownership. Never traverse a symlink, including directory links.
        private static func visit(
            _ fd: Int32,
            prefix: [UInt8],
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
                let name = withUnsafeBytes(of: item.pointee.d_name) {
                    Array($0.prefix(while: { $0 != 0 }))
                }
                if name == [46] || name == [46, 46] { continue }
                let path = prefix + name
                let component = name.map(Int8.init(bitPattern:)) + [0]
                var info = stat()
                guard fstatat(fd, component, &info, AT_SYMLINK_NOFOLLOW) == 0 else {
                    throw failure()
                }
                let value: String
                switch WorkspaceFile.type(of: info.st_mode) {
                case .directory:
                    value = #"["directory"]"#
                    let child = openat(
                        fd,
                        component,
                        O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
                    )
                    guard child >= 0 else { throw failure() }
                    try visit(child, prefix: path + [47], into: &entries)
                case .link:
                    var buffer = [CChar](repeating: 0, count: max(256, Int(info.st_size) + 1))
                    while true {
                        let count = readlinkat(fd, component, &buffer, buffer.count)
                        guard count >= 0 else { throw failure() }
                        if count < buffer.count {
                            let target = buffer.prefix(count).map(UInt8.init(bitPattern:))
                            value = #"["link",\#(quoted(target))]"#
                            break
                        }
                        buffer += Array(repeating: 0, count: buffer.count)
                    }
                case .file:
                    let file = openat(fd, component, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC)
                    guard file >= 0 else { throw failure() }
                    defer { _ = close(file) }
                    var opened = stat()
                    guard fstat(file, &opened) == 0, opened.st_ino == info.st_ino,
                        opened.st_dev == info.st_dev
                    else {
                        throw WorkspaceFileError.unsafePath
                    }
                    let digest = try WorkspaceFile.sha256 {
                        try WorkspaceFile.read(file, limit: Int64.max, consume: $0)
                    }
                    guard digest.size == info.st_size else {
                        throw WorkspaceFileError.unsafePath
                    }
                    value = #"["file","\#(digest.hex)"]"#
                case .other: throw WorkspaceFileError.unsafePath
                }
                var after = stat()
                guard fstatat(fd, component, &after, AT_SYMLINK_NOFOLLOW) == 0,
                    after.st_ino == info.st_ino, after.st_dev == info.st_dev,
                    after.st_mode == info.st_mode
                else { throw WorkspaceFileError.unsafePath }
                entries.append(Entry(path: path, mode: Int(info.st_mode & 0o7777), value: value))
            }
        }
    #endif
}
