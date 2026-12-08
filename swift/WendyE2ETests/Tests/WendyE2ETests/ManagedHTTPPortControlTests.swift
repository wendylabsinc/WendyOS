#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    @Suite struct ManagedHTTPPortControlTests {
        private struct Settings {
            let path: URL
            func put(_ name: String, _ text: String) throws {
                try Data(text.utf8).write(to: path.appendingPathComponent(name))
            }
            func allowOnly(_ port: Int) throws {
                try put("ip_unprivileged_port_start", String(port))
                try put("ip_local_port_range", port == 65535 ? "1 65534" : "\(port + 1) 65535")
            }
            func select(
                excluding: Set<Int> = [],
                probe: (Int) throws -> Void = ManagedHTTPPort.requireAvailable
            ) throws -> ManagedHTTPPort.Selection {
                try ManagedHTTPPort.select(settings: path, excluding: excluding, probe: probe)
            }
        }

        private func withSettings(_ test: (Settings) throws -> Void) throws {
            let settings = Settings(
                path: FileManager.default.temporaryDirectory.appendingPathComponent(
                    "managed-port-" + UUID().uuidString
                )
            )
            try FileManager.default.createDirectory(
                at: settings.path,
                withIntermediateDirectories: false
            )
            defer {
                do { try FileManager.default.removeItem(at: settings.path) } catch {
                    Issue.record(error)
                }
            }
            try settings.put("ip_local_port_range", "32768\t60999\n")
            try settings.put("ip_unprivileged_port_start", "1024\n")
            try test(settings)
        }

        @Test func reportsKernelBoundsAndExcludesSibling() throws {
            try withSettings { settings in
                let selection = try settings.select()
                #expect(selection.port >= 1024 && selection.port <= 65535)
                #expect(!(32768...60999).contains(selection.port))
                #expect(
                    selection.diagnostic
                        == "managed HTTP port=\(selection.port) ephemeral=32768-60999 firstUnprivileged=1024"
                )
                try settings.allowOnly(selection.port)
                do {
                    _ = try settings.select(excluding: [selection.port])
                    Issue.record("Selected an excluded port")
                } catch let failure as ManagedHTTPPort.Failure {
                    #expect(failure.description.contains("0 probes"))
                }
                try settings.put("ip_local_port_range", "1 65535")
                #expect(throws: ManagedHTTPPort.Failure.self) { try settings.select() }
            }
        }

        @Test func rejectsMissingUnreadableAndMalformedSettings() throws {
            try withSettings { settings in
                for (name, values) in [
                    (
                        "ip_local_port_range",
                        ["", "32768", "60999 32768", "1 65536", "0 32768", "1 -1", "1 2 3", "1 x"]
                    ),
                    ("ip_unprivileged_port_start", ["", "-1", "65536", "1 2"]),
                ] {
                    let url = settings.path.appendingPathComponent(name)
                    let original = try Data(contentsOf: url)
                    try FileManager.default.removeItem(at: url)
                    #expect(throws: (any Error).self) { try settings.select() }
                    try FileManager.default.createDirectory(
                        at: url,
                        withIntermediateDirectories: false
                    )
                    #expect(throws: (any Error).self) { try settings.select() }
                    try FileManager.default.removeItem(at: url)
                    for value in values {
                        try settings.put(name, value)
                        #expect(throws: ManagedHTTPPort.Failure.self) { try settings.select() }
                    }
                    try original.write(to: url)
                }
            }
        }

        @Test func retriesOnlyAddressInUseWithAtMost32DistinctPorts() throws {
            try withSettings { settings in
                var tried = [Int]()
                #expect(throws: ManagedHTTPPort.Failure.self) {
                    try settings.select { port in
                        tried.append(port)
                        throw POSIXError(.EADDRINUSE)
                    }
                }
                #expect(tried.count == 32 && Set(tried).count == 32)
                tried.removeAll()
                do {
                    _ = try settings.select { port in
                        tried.append(port)
                        throw POSIXError(.EACCES)
                    }
                    Issue.record("Unexpected probe error was ignored")
                } catch let error as POSIXError { #expect(error.code == .EACCES) }
                #expect(tried.count == 1)
            }
        }

        private func withSocket(_ family: Int32, _ body: (Int32) throws -> Void) throws {
            #if os(Linux)
                let fd = socket(family, Int32(SOCK_STREAM.rawValue), 0)
            #else
                let fd = socket(family, SOCK_STREAM, 0)
            #endif
            try #require(fd >= 0)
            defer { _ = close(fd) }
            try body(fd)
        }

        private func withLoopback<Result>(
            family: Int32,
            port: Int = 0,
            _ body: (UnsafePointer<sockaddr>, socklen_t) throws -> Result
        ) rethrows -> Result {
            if family == AF_INET {
                var addr = sockaddr_in()
                addr.sin_family = sa_family_t(family)
                addr.sin_port = UInt16(port).bigEndian
                addr.sin_addr.s_addr = UInt32(INADDR_LOOPBACK).bigEndian
                return try withUnsafePointer(to: &addr) { p in
                    try p.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        try body($0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
            }
            var addr = sockaddr_in6()
            addr.sin6_family = sa_family_t(family)
            addr.sin6_port = UInt16(port).bigEndian
            addr.sin6_addr = in6addr_loopback
            return try withUnsafePointer(to: &addr) { p in
                try p.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    try body($0, socklen_t(MemoryLayout<sockaddr_in6>.size))
                }
            }
        }

        private func portOf(_ fd: Int32) throws -> Int {
            var address = sockaddr_storage()
            var size = socklen_t(MemoryLayout<sockaddr_storage>.size)
            return try withUnsafeMutablePointer(to: &address) { p in
                try p.withMemoryRebound(to: sockaddr.self, capacity: 1) { address in
                    try #require(getsockname(fd, address, &size) == 0)
                    if Int32(address.pointee.sa_family) == AF_INET6 {
                        return address.withMemoryRebound(to: sockaddr_in6.self, capacity: 1) {
                            Int(UInt16(bigEndian: $0.pointee.sin6_port))
                        }
                    }
                    return address.withMemoryRebound(to: sockaddr_in.self, capacity: 1) {
                        Int(UInt16(bigEndian: $0.pointee.sin_port))
                    }
                }
            }
        }

        private func requireOccupied(_ port: Int) throws {
            try withSettings { settings in
                try settings.allowOnly(port)
                do {
                    _ = try settings.select()
                    Issue.record("Selected occupied port \(port)")
                } catch let error as ManagedHTTPPort.Failure {
                    #expect(error.description.contains("in 1 probes"))
                }
            }
        }

        @Test(arguments: [AF_INET, AF_INET6])
        func occupiedLoopbackListenerPreventsWildcardBind(family: Int32) throws {
            try withSocket(family) { listener in
                if family == AF_INET6 {
                    var yes: Int32 = 1
                    try #require(
                        setsockopt(
                            listener,
                            Int32(IPPROTO_IPV6),
                            IPV6_V6ONLY,
                            &yes,
                            socklen_t(MemoryLayout<Int32>.size)
                        ) == 0
                    )
                }
                try #require(withLoopback(family: family) { bind(listener, $0, $1) } == 0)
                try #require(listen(listener, 1) == 0)
                try requireOccupied(portOf(listener))
            }
        }

        @Test func connectedOutboundSourceIsOccupiedWithoutAListener() throws {
            try withSocket(AF_INET) { server in
                try #require(withLoopback(family: AF_INET) { bind(server, $0, $1) } == 0)
                try #require(listen(server, 1) == 0)
                let port = try portOf(server)
                try withSocket(AF_INET) { client in
                    try #require(
                        withLoopback(family: AF_INET, port: port) { connect(client, $0, $1) } == 0
                    )
                    let peer = accept(server, nil, nil)
                    try #require(peer >= 0)
                    defer { _ = close(peer) }
                    let source = try portOf(client)
                    try withSocket(AF_INET) { check in
                        let rc = withLoopback(family: AF_INET, port: source) {
                            connect(check, $0, $1)
                        }
                        #expect(rc == -1 && errno == ECONNREFUSED)
                    }
                    try requireOccupied(source)
                }
            }
        }
    }
#endif
