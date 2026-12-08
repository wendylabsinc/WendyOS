#if os(macOS)
    import Darwin

    /// Dedicated local listeners for Apps HTTP/counter and TCP preflight controls.
    /// A caller owns the returned descriptor and must close it after joined workers.
    enum AppsLoopbackListener {
        enum Failure: Error { case socket }

        static func make(port: UInt16) throws -> Int32 {
            let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
            guard fd >= 0 else { throw Failure.socket }
            do {
                var one: Int32 = 1
                guard
                    setsockopt(
                        fd,
                        SOL_SOCKET,
                        SO_REUSEADDR,
                        &one,
                        socklen_t(MemoryLayout<Int32>.size)
                    ) == 0,
                    fcntl(fd, F_SETFD, FD_CLOEXEC) == 0,
                    fcntl(fd, F_SETFL, O_NONBLOCK) == 0
                else { throw Failure.socket }
                var address = sockaddr_in()
                address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
                address.sin_family = sa_family_t(AF_INET)
                address.sin_port = port.bigEndian
                address.sin_addr = in_addr(s_addr: inet_addr("127.0.0.1"))
                let result = withUnsafePointer(to: &address) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        Darwin.bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                guard result == 0, Darwin.listen(fd, 16) == 0 else { throw Failure.socket }
                return fd
            } catch {
                _ = Darwin.close(fd)
                throw error
            }
        }
    }
#endif
