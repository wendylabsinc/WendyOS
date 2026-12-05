#if os(macOS) || os(Linux)
    import Foundation
    #if os(Linux)
        import Glibc
        import CoreFoundation
        #if canImport(CDispatch)
            import CDispatch
        #endif
    #else
        import Darwin
    #endif

    /// The scenario owns its projected config even if the enrollment driver never starts.
    enum DevCloudEnrollmentProjection {
        struct CleanupFailure: Error {
            let primary, cleanup: any Error
        }

        static func withCleanup(
            home: String,
            work: String,
            configDirectory: String,
            source: String,
            body: () async throws -> Void
        ) async throws {
            let directory = URL(fileURLWithPath: configDirectory)
            guard home.hasPrefix("/"), work == home + "/work", configDirectory == home + "/.wendy",
                source.hasPrefix("/")
            else {
                throw AppTerminalError(
                    "Expected the enrollment scenario's private HOME and work directory"
                )
            }
            let identity = try DevCloudPrivateStore.Identity(directory)
            let fd = open(directory.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else {
                throw AppTerminalError("Cannot open the enrollment projection directory")
            }
            defer { _ = close(fd) }
            var parent = stat()
            guard fstat(fd, &parent) == 0, UInt64(exactly: parent.st_dev) == identity.device,
                UInt64(parent.st_ino) == identity.inode, parent.st_uid == identity.uid
            else { throw AppTerminalError("Enrollment projection directory changed during open") }

            // The common setup permits a same-file source in other scenarios.
            // Here only a separate scenario copy can be retired.
            var original = stat()
            var projected = stat()
            #if os(Linux)
                let regular = Glibc.S_IFREG
                let mask = Glibc.S_IFMT
            #else
                let regular = Darwin.S_IFREG
                let mask = Darwin.S_IFMT
            #endif
            func separateProjection() -> Bool {
                projected.st_mode & mask == regular && projected.st_uid == getuid()
                    && projected.st_nlink == 1 && projected.st_mode & 0o7777 == 0o600
                    && (original.st_dev != projected.st_dev || original.st_ino != projected.st_ino)
            }
            guard stat(source, &original) == 0,
                fstatat(fd, "config.json", &projected, AT_SYMLINK_NOFOLLOW) == 0,
                separateProjection()
            else { throw AppTerminalError("A separate private enrollment projection is required") }

            var primary: (any Error)?
            do { try await body() } catch { primary = error }
            do {
                guard try DevCloudPrivateStore.Identity(directory) == identity else {
                    throw AppTerminalError("Enrollment projection directory changed before cleanup")
                }
                if fstatat(fd, "config.json", &projected, AT_SYMLINK_NOFOLLOW) == 0 {
                    guard separateProjection(), unlinkat(fd, "config.json", 0) == 0 else {
                        throw AppTerminalError(
                            "Could not retire the separate enrollment projection"
                        )
                    }
                } else if errno != ENOENT {
                    throw AppTerminalError("Could not inspect the enrollment projection")
                }
                guard fstatat(fd, "config.json", &projected, AT_SYMLINK_NOFOLLOW) == -1,
                    errno == ENOENT
                else {
                    throw AppTerminalError("Enrollment projection is still present")
                }
            } catch {
                if let primary { throw CleanupFailure(primary: primary, cleanup: error) }
                throw error
            }
            if let primary { throw primary }
        }
    }
#endif
