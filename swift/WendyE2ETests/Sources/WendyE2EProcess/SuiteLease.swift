#if os(macOS) || os(Linux)
    import Foundation
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    /// Owned by one invocation of E2ETest.sh; direct SwiftPM runs have no outer watchdog.
    enum SuiteLease {
        static let path = ProcessInfo.processInfo.environment["WENDY_E2E_PROCESS_LEASE"]

        static func register() throws -> Int32? {
            guard let path else { return nil }
            let fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW)
            var info = stat()
            guard fd >= 0 else { throw SupervisionFailure() }
            guard flock(fd, LOCK_SH | LOCK_NB) == 0, fstat(fd, &info) == 0,
                info.st_nlink == 1, info.st_uid == geteuid(), info.st_mode & S_IFMT == S_IFREG
            else {
                close(fd)
                throw SupervisionFailure()
            }
            return fd
        }

        static var revoked: Bool { path.map { access($0, F_OK) != 0 } ?? false }
    }
#endif
