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

package enum FirstAppChange: Codable, Sendable {
    case directory(String, allowExisting: Bool = false)
    case text(String, String)
    case bytes(String, Data)
    case copy(String, to: String)
    case mode(String, Int)
    case link(String, to: String)
    case remove(String)
}

#if os(macOS) || os(Linux)
    extension WorkspaceDirectory {
        package enum Creation { case privateFiles, processUmask }

        package func apply(_ changes: [FirstAppChange], creation: Creation) throws {
            let mode: UInt16 = creation == .privateFiles ? 0o600 : 0o666
            func overwrite(_ bytes: Data, _ name: String) throws {
                try writeDirect(
                    bytes,
                    to: name,
                    append: false,
                    limit: 1_048_576,
                    mode: mode,
                    requireSingleLink: true
                )
            }
            for change in changes {
                switch change {
                case .directory(let name, let existing):
                    try makeDirectory(
                        name,
                        allowExisting: existing,
                        mode: creation == .privateFiles ? 0o700 : 0o777
                    )
                case .text(let name, let text):
                    try overwrite(Data(text.utf8), name)
                case .bytes(let name, let bytes):
                    try overwrite(bytes, name)
                case .copy(let name, let destination):
                    var data = Data()
                    try parent(of: name) { directory, leaf in
                        let input = openat(
                            directory,
                            leaf,
                            O_RDONLY | O_NONBLOCK | O_CLOEXEC | O_NOFOLLOW
                        )
                        guard input >= 0 else { throw WorkspaceFileError.unsafePath }
                        defer { _ = close(input) }
                        _ = try WorkspaceFile.read(input, limit: 1_048_576) { data.append($0) }
                    }
                    try overwrite(data, destination)
                case .mode(let name, let mode):
                    try direct(name) { leaf in
                        guard (0...0o7777).contains(mode) else {
                            throw WorkspaceFileError.unsafePath
                        }
                        let file = openat(fd, leaf, O_RDONLY | O_NONBLOCK | O_CLOEXEC | O_NOFOLLOW)
                        guard file >= 0 else { throw WorkspaceFileError.unsafePath }
                        defer { _ = close(file) }
                        var info = stat()
                        guard fstat(file, &info) == 0,
                            WorkspaceFile.type(of: info.st_mode) == .file,
                            info.st_nlink == 1, fchmod(file, mode_t(mode)) == 0
                        else { throw WorkspaceFileError.unsafePath }
                    }
                case .link(let name, let target):
                    try direct(name) { leaf in
                        guard !target.utf8.contains(0), symlinkat(target, fd, leaf) == 0 else {
                            throw WorkspaceFileError.unsafePath
                        }
                    }
                case .remove(let name):
                    try direct(name) { leaf in
                        guard unlinkat(fd, leaf, 0) == 0 else {
                            throw WorkspaceFileError.unsafePath
                        }
                    }
                }
            }
        }

        private func direct(_ name: String, _ body: (String) throws -> Void) throws {
            guard !name.contains("/") else { throw WorkspaceFileError.unsafePath }
            try parent(of: name) { _, leaf in try body(leaf) }
        }
    }
#endif
