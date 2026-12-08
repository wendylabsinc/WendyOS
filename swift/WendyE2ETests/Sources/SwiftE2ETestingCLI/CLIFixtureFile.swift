#if os(macOS) || os(Linux)
    import ArgumentParser
    import Foundation
    import WendyE2ETesting

    #if canImport(Darwin)
        import Darwin
    #else
        import Glibc
    #endif

    enum CLIFixtureFile {
        static func sameFile(_ lhs: URL, _ rhs: URL) -> Bool {
            if lhs.standardizedFileURL.resolvingSymlinksInPath().path
                == rhs.standardizedFileURL.resolvingSymlinksInPath().path
            {
                return true
            }
            var a = stat()
            var b = stat()
            return stat(lhs.path, &a) == 0 && stat(rhs.path, &b) == 0 && a.st_dev == b.st_dev
                && a.st_ino == b.st_ino
        }

        static func readRegular(_ source: URL, excluding excluded: URL? = nil) throws -> Data {
            let invalid = ValidationError("Could not read the CLI fixture as a regular file.")
            let fd = open(source.path, O_RDONLY | O_CLOEXEC | O_NONBLOCK)
            guard fd >= 0 else { throw invalid }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? handle.close() }
            var input = stat()
            guard fstat(fd, &input) == 0, (input.st_mode & S_IFMT) == S_IFREG else {
                throw invalid
            }
            if let excluded {
                var personal = stat()
                if stat(excluded.path, &personal) == 0 {
                    guard personal.st_dev != input.st_dev || personal.st_ino != input.st_ino else {
                        throw invalid
                    }
                } else if errno != ENOENT {
                    throw invalid
                }
            }
            return try handle.readToEnd() ?? Data()
        }

        static func object(_ bytes: Data, requireUniqueKeys: Bool = false) throws -> [String: Any] {
            do {
                return try WendyFixtureJSON.object(bytes, requireUniqueKeys: requireUniqueKeys)
            } catch WendyFixtureJSON.Failure.repeatedMembers {
                throw ValidationError("Repeated JSON members in the dedicated fixture.")
            } catch WendyFixtureJSON.Failure.invalidObject {
                throw ValidationError("Expected a JSON object in device cache preflight.")
            } catch {
                throw ValidationError("Expected a UTF-8 JSON object in device cache preflight.")
            }
        }

        /// The same-directory inode is complete and private before it acquires a visible name.
        static func publish(
            _ bytes: Data,
            to destination: URL,
            exclusive: Bool = false
        ) throws {
            let parent = destination.deletingLastPathComponent()
            if !FileManager.default.fileExists(atPath: parent.path) {
                try FileManager.default.createDirectory(
                    at: parent,
                    withIntermediateDirectories: true,
                    attributes: [.posixPermissions: 0o700]
                )
            }
            var template = Array(
                parent.appendingPathComponent(".wendy-cache-XXXXXX").path.utf8CString
            )
            let fd = mkstemp(&template)
            guard fd >= 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
            let temp = template.withUnsafeBufferPointer { String(cString: $0.baseAddress!) }
            defer { _ = unlink(temp) }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            guard fchmod(fd, 0o600) == 0 else {
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
            try handle.write(contentsOf: bytes)
            try handle.close()
            let status = exclusive ? link(temp, destination.path) : rename(temp, destination.path)
            if status != 0 {
                if exclusive && errno == EEXIST {
                    throw ValidationError("Fixture appeared during preparation; retry the run.")
                }
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
        }
    }
#endif
