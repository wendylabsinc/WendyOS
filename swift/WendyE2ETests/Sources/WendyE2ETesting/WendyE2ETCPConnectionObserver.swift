#if os(macOS) || os(Linux)
    import Foundation
    import Synchronization
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    public enum WendyE2EConnectionObservationError: Error, Sendable {
        case systemCall(operation: String, code: Int32)
        case closed
        case unsupportedSession
        case invalidSnapshot
        case authenticatedSavedDefault
    }

    /// One loopback queue on this host. Construction proves a real TCP handshake;
    /// each drain returns only contacts queued since the preceding drain.
    public final class WendyE2ETCPConnectionObserver: Sendable {
        public let endpoint: String
        public let positiveControl: Int
        private let descriptor: Mutex<Int32?>

        public convenience init() throws {
            try self.init(requestedPort: nil)
        }

        /// Binds the observer to the selected loopback port and proves a real handshake there.
        public convenience init(port: UInt16) throws {
            try self.init(requestedPort: port)
        }

        private init(requestedPort: UInt16?) throws {
            let fd = try Self.socket()
            var transferred = false
            defer { if !transferred { Self.closeFD(fd) } }
            var reuseAddress: Int32 = 1
            guard
                setsockopt(
                    fd,
                    SOL_SOCKET,
                    SO_REUSEADDR,
                    &reuseAddress,
                    socklen_t(MemoryLayout<Int32>.size)
                ) == 0
            else { throw Self.failure("reuse address") }
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_port = in_port_t((requestedPort ?? 0).bigEndian)
            address.sin_addr.s_addr = inet_addr("127.0.0.1")
            #if os(macOS)
                address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
            #endif
            let size = socklen_t(MemoryLayout<sockaddr_in>.size)
            try Self.withAddress(&address) {
                guard bind(fd, $0, size) == 0 else { throw Self.failure("bind") }
            }
            guard listen(fd, 128) == 0 else { throw Self.failure("listen") }
            var length = size
            try Self.withAddress(&address) {
                guard getsockname(fd, $0, &length) == 0 else { throw Self.failure("getsockname") }
            }
            endpoint = "127.0.0.1:\(UInt16(bigEndian: address.sin_port))"
            let client = try Self.socket()
            defer { Self.closeFD(client) }
            try Self.nonblocking(client)
            let connected = Self.withAddress(&address) { connect(client, $0, size) }
            guard connected == 0 || errno == EINPROGRESS else { throw Self.failure("connect") }
            try Self.ready(client, event: Int16(POLLOUT))
            var socketError: Int32 = 0
            var errorSize = socklen_t(MemoryLayout<Int32>.size)
            guard getsockopt(client, SOL_SOCKET, SO_ERROR, &socketError, &errorSize) == 0 else {
                throw Self.failure("connect status")
            }
            guard socketError == 0 else {
                throw WendyE2EConnectionObservationError.systemCall(
                    operation: "connect",
                    code: socketError
                )
            }
            try Self.ready(fd, event: Int16(POLLIN))
            let accepted = accept(fd, nil, nil)
            guard accepted >= 0 else { throw Self.failure("positive accept") }
            Self.closeFD(accepted)
            try Self.nonblocking(fd)
            descriptor = Mutex(fd)
            positiveControl = 1
            transferred = true
        }

        public func drain() throws -> Int {
            try descriptor.withLock { fd in
                guard let fd else { throw WendyE2EConnectionObservationError.closed }
                var count = 0
                while true {
                    let accepted = accept(fd, nil, nil)
                    if accepted >= 0 {
                        count += 1
                        Self.closeFD(accepted)
                        continue
                    }
                    if errno == EINTR { continue }
                    if errno == EAGAIN || errno == EWOULDBLOCK { return count }
                    throw Self.failure("accept")
                }
            }
        }

        public func close() {
            descriptor.withLock { fd in
                if let fd { Self.closeFD(fd) }
                fd = nil
            }
        }

        deinit { close() }

        private static func socket() throws -> Int32 {
            #if os(macOS)
                let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
            #else
                let fd = Glibc.socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #endif
            guard fd >= 0 else { throw failure("socket") }
            guard fcntl(fd, F_SETFD, FD_CLOEXEC) == 0 else {
                let error = failure("close-on-exec")
                closeFD(fd)
                throw error
            }
            return fd
        }

        private static func nonblocking(_ fd: Int32) throws {
            let flags = fcntl(fd, F_GETFL)
            guard flags >= 0, fcntl(fd, F_SETFL, flags | O_NONBLOCK) == 0 else {
                throw failure("nonblocking")
            }
        }

        private static func ready(_ fd: Int32, event: Int16) throws {
            let deadline = ContinuousClock.now.advanced(by: .seconds(2))
            while true {
                guard ContinuousClock.now < deadline else {
                    throw WendyE2EConnectionObservationError.systemCall(
                        operation: "handshake",
                        code: ETIMEDOUT
                    )
                }
                let remaining = ContinuousClock.now.duration(to: deadline).components
                let milliseconds = Int32(
                    max(
                        0,
                        min(
                            2000,
                            Double(remaining.seconds) * 1000 + Double(remaining.attoseconds) / 1e15
                        )
                    )
                )
                var item = pollfd(fd: fd, events: event, revents: 0)
                let status = poll(&item, 1, milliseconds)
                if status < 0 && errno == EINTR { continue }
                guard status > 0 else {
                    throw WendyE2EConnectionObservationError.systemCall(
                        operation: "handshake",
                        code: status == 0 ? ETIMEDOUT : errno
                    )
                }
                return
            }
        }

        private static func withAddress<T>(
            _ address: inout sockaddr_in,
            _ body: (UnsafeMutablePointer<sockaddr>) throws -> T
        ) rethrows -> T {
            try withUnsafeMutablePointer(to: &address) {
                try $0.withMemoryRebound(to: sockaddr.self, capacity: 1, body)
            }
        }

        private static func failure(_ operation: String) -> WendyE2EConnectionObservationError {
            .systemCall(operation: operation, code: errno)
        }

        private static func closeFD(_ fd: Int32) {
            #if os(macOS)
                _ = Darwin.close(fd)
            #else
                _ = Glibc.close(fd)
            #endif
        }
    }
#endif
