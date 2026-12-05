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

#if os(macOS) || os(Linux)
    package struct WorkspaceDirectory {
        let fd: Int32
        package init(fd: Int32) { self.fd = fd }

        package func makeDirectory(
            _ path: String,
            allowExisting: Bool = true,
            mode: UInt16 = 0o700
        ) throws {
            try parent(of: path) { directory, name in
                if mkdirat(directory, name, mode_t(mode)) != 0 {
                    guard errno == EEXIST else { throw WorkspaceFileError.io }
                    guard allowExisting else { throw WorkspaceFileError.alreadyExists }
                }
                let child = openat(
                    directory,
                    name,
                    O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
                )
                guard child >= 0 else { throw WorkspaceFileError.unsafePath }
                _ = close(child)
            }
        }

        package func writeDirect(
            _ data: Data,
            to path: String,
            append: Bool,
            limit: Int,
            mode: UInt16 = 0o600,
            requireSingleLink: Bool = false
        ) throws {
            guard limit >= 0, data.count <= limit else { throw WorkspaceFileError.tooLarge }
            try parent(of: path) { directory, name in
                let file = openat(
                    directory,
                    name,
                    O_WRONLY | O_CREAT | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC
                        | (append ? O_APPEND : 0),
                    mode_t(mode)
                )
                guard file >= 0 else { throw WorkspaceFileError.unsafePath }
                defer { _ = close(file) }
                var info = stat()
                guard fstat(file, &info) == 0 else { throw WorkspaceFileError.io }
                guard WorkspaceFile.type(of: info.st_mode) == .file,
                    !requireSingleLink || info.st_nlink == 1
                else {
                    throw WorkspaceFileError.notRegular
                }
                if append {
                    guard info.st_size >= 0, info.st_size <= Int64(limit - data.count) else {
                        throw WorkspaceFileError.tooLarge
                    }
                } else {
                    guard ftruncate(file, 0) == 0 else { throw WorkspaceFileError.io }
                }
                try FileHandle(fileDescriptor: file, closeOnDealloc: false).write(
                    contentsOf: data
                )
            }
        }

        package func parent<Result>(
            of path: String,
            _ body: (Int32, String) throws -> Result
        ) throws -> Result {
            let parts = path.split(separator: "/", omittingEmptySubsequences: false).map(
                String.init
            )
            guard !path.hasPrefix("/"), !path.utf8.contains(0),
                !parts.isEmpty, parts.allSatisfy({ !$0.isEmpty && $0 != ".." })
            else { throw WorkspaceFileError.unsafePath }
            var directory = fd
            var opened: [Int32] = []
            defer { for file in opened.reversed() { _ = close(file) } }
            for part in parts.dropLast() where part != "." {
                let next = openat(
                    directory,
                    part,
                    O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC
                )
                guard next >= 0 else { throw WorkspaceFileError.unsafePath }
                opened.append(next)
                directory = next
            }
            guard let name = parts.last, name != "." else { throw WorkspaceFileError.unsafePath }
            return try body(directory, name)
        }
    }
#endif
