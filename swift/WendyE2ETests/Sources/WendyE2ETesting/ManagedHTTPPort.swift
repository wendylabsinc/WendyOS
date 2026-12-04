#if os(macOS) || os(Linux)
    package import Foundation
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    package enum ManagedHTTPPort {
        package struct Selection {
            package let port: Int
            let ephemeral: ClosedRange<Int>
            let floor: Int

            package var diagnostic: String {
                "managed HTTP port=\(port) ephemeral=\(ephemeral.lowerBound)-\(ephemeral.upperBound) firstUnprivileged=\(floor)"
            }
        }

        package struct Failure: Error, CustomStringConvertible {
            package let description: String
        }

        package static func select(
            settings: URL = URL(fileURLWithPath: "/proc/sys/net/ipv4"),
            excluding: Set<Int>,
            probe: (Int) throws -> Void = requireAvailable
        ) throws -> Selection {
            func numbers(_ name: String, count: Int) throws -> [Int] {
                let input = try FileHandle(forReadingFrom: settings.appendingPathComponent(name))
                defer { try? input.close() }
                let bytes = try input.readToEnd() ?? Data()
                guard let text = String(data: bytes, encoding: .ascii) else {
                    throw Failure(description: "Invalid \(name)")
                }
                let fields = text.split(whereSeparator: \.isWhitespace)
                guard fields.count == count else { throw Failure(description: "Invalid \(name)") }
                return try fields.map {
                    guard $0.utf8.allSatisfy({ (48...57).contains($0) }), let value = Int($0) else {
                        throw Failure(description: "Invalid \(name)")
                    }
                    return value
                }
            }

            let bounds = try numbers("ip_local_port_range", count: 2)
            let floor = try numbers("ip_unprivileged_port_start", count: 1)[0]
            guard (1...65535).contains(bounds[0]), (bounds[0]...65535).contains(bounds[1]),
                (0...65535).contains(floor)
            else {
                throw Failure(description: "Invalid guest TCP port settings")
            }
            let ephemeral = bounds[0]...bounds[1]
            var candidates = (max(1024, floor)...65535).filter {
                !ephemeral.contains($0) && !excluding.contains($0)
            }
            let attempts = min(32, candidates.count)
            for _ in 0..<attempts {
                let index = Int.random(in: candidates.indices)
                candidates.swapAt(index, candidates.count - 1)
                let port = candidates.removeLast()
                do { try probe(port) } catch let error as POSIXError where error.code == .EADDRINUSE
                { continue }
                return Selection(port: port, ephemeral: ephemeral, floor: floor)
            }
            throw Failure(
                description:
                    "no free managed HTTP port in \(attempts) probes outside \(bounds[0])-\(bounds[1]) (floor \(floor))"
            )
        }

        /// Match the managed-port preflight on both wildcard families before writing a project.
        package static func requireAvailable(_ port: Int) throws {
            guard let number = UInt16(exactly: port), number > 0 else {
                throw Failure(description: "Invalid service port")
            }
            var held = [Int32]()
            defer { for fd in held { _ = close(fd) } }
            for family in [AF_INET, AF_INET6] {
                #if os(Linux)
                    let fd = socket(family, Int32(SOCK_STREAM.rawValue), 0)
                #else
                    let fd = socket(family, SOCK_STREAM, 0)
                #endif
                if fd < 0 && family == AF_INET6 && errno == EAFNOSUPPORT { continue }
                guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                held.append(fd)
                var rc: Int32
                if family == AF_INET {
                    var addr = sockaddr_in()
                    addr.sin_family = sa_family_t(family)
                    addr.sin_port = number.bigEndian
                    rc = withUnsafePointer(to: &addr) {
                        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                            bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                        }
                    }
                } else {
                    var yes: Int32 = 1
                    guard
                        setsockopt(
                            fd,
                            Int32(IPPROTO_IPV6),
                            IPV6_V6ONLY,
                            &yes,
                            socklen_t(MemoryLayout<Int32>.size)
                        ) == 0
                    else {
                        throw POSIXError(.init(rawValue: errno) ?? .EIO)
                    }
                    var addr = sockaddr_in6()
                    addr.sin6_family = sa_family_t(family)
                    addr.sin6_port = number.bigEndian
                    rc = withUnsafePointer(to: &addr) {
                        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                            bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in6>.size))
                        }
                    }
                }
                guard rc == 0, listen(fd, 1) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
            }
        }
    }
#endif
