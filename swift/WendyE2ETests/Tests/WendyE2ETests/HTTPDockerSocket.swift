import WendyE2ETesting

#if os(Linux)
    import CDispatch
    import CoreFoundation
    import Glibc
#endif

/// The managed HTTP fixtures may use Docker only when the daemon accepting
/// connections at the standard socket belongs to the CLI's mount namespace.
enum HTTPDockerSocket {
    @discardableResult
    static func requireLocalPeer(_ cli: WendyE2ESession) throws -> Int32 {
        guard cli.machine.isLocal, cli.machine.os == .linux else {
            throw AppTerminalError("HTTP build requires the local Linux CLI")
        }
        #if os(Linux)
            return try verify(path: "/run/docker.sock")
        #else
            throw AppTerminalError("Docker peer credentials require Linux")
        #endif
    }

    #if os(Linux)
        @discardableResult
        static func verify(path: String, namespace: String = "/proc/self/ns/mnt") throws -> Int32 {
            let fd = socket(AF_UNIX, Int32(SOCK_STREAM.rawValue | SOCK_CLOEXEC.rawValue), 0)
            guard fd >= 0 else { throw AppTerminalError("Docker peer socket errno \(errno)") }
            defer { _ = close(fd) }
            var bound = timeval(tv_sec: 3, tv_usec: 0)
            guard
                setsockopt(
                    fd,
                    SOL_SOCKET,
                    SO_SNDTIMEO,
                    &bound,
                    socklen_t(MemoryLayout<timeval>.size)
                ) == 0
            else {
                throw AppTerminalError("Set Docker socket connect timeout errno \(errno)")
            }
            var address = sockaddr_un()
            address.sun_family = sa_family_t(AF_UNIX)
            let bytes = Array(path.utf8)
            guard !bytes.isEmpty, !bytes.contains(0),
                bytes.count < MemoryLayout.size(ofValue: address.sun_path)
            else {
                throw AppTerminalError("Invalid Docker socket pathname")
            }
            withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
            let connected = withUnsafePointer(to: &address) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            guard connected == 0 else {
                throw AppTerminalError("Connect Docker socket errno \(errno)")
            }
            var credentials = [Int32](repeating: 0, count: 3)
            let expected = socklen_t(credentials.count * MemoryLayout<Int32>.size)
            var length = expected
            let status = credentials.withUnsafeMutableBytes {
                getsockopt(fd, SOL_SOCKET, SO_PEERCRED, $0.baseAddress, &length)
            }
            guard status == 0, length == expected, credentials[0] > 0 else {
                throw AppTerminalError("Missing Docker socket peer PID")
            }
            var local = stat()
            var peer = stat()
            guard fstatat(AT_FDCWD, namespace, &local, 0) == 0,
                fstatat(AT_FDCWD, "/proc/\(credentials[0])/ns/mnt", &peer, 0) == 0
            else { throw AppTerminalError("Inspect Docker mount namespace errno \(errno)") }
            guard local.st_dev == peer.st_dev, local.st_ino == peer.st_ino else {
                throw AppTerminalError("Docker daemon belongs to a different mount namespace")
            }
            return credentials[0]
        }
    #endif
}
