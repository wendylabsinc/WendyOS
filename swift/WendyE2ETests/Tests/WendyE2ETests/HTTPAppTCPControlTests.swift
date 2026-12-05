#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    @Suite struct HTTPAppTCPControlTests {
        @Test func checksOneBoundPortBeforeAndAfterListen() async throws {
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #else
                let fd = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            try #require(fd >= 0)
            var listenerOpen = true
            defer { if listenerOpen { _ = close(fd) } }
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_addr.s_addr = inet_addr("127.0.0.1")
            var size = socklen_t(MemoryLayout<sockaddr_in>.size)
            try withUnsafeMutablePointer(to: &address) { ptr in
                try ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    try #require(bind(fd, $0, size) == 0)
                    try #require(getsockname(fd, $0, &size) == 0)
                }
            }
            let app = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector,
                mode: .prebuiltCompose,
                managedPort: Int(UInt16(bigEndian: address.sin_port))
            )
            try await WendyE2ESession.with(.current) { cli in
                try await app.checkTCP(cli, .unused)
                #if os(macOS)
                    let deniedProfile =
                        "(version 1)(allow default)(deny network-outbound (remote tcp \"127.0.0.1:\(app.port)\"))"
                    try await HTTPAppFixture.checkTCP(
                        cli,
                        .denied,
                        host: "127.0.0.1",
                        port: app.port,
                        sandboxProfile: deniedProfile
                    )
                #endif
                do {
                    try await app.checkTCP(cli, .ready)
                    Issue.record("Readiness accepted a bound port without a listener")
                } catch {
                    #expect(
                        String(describing: error).contains(
                            "CLI claimed readiness before declared TCP probe passed"
                        )
                    )
                }
                try #require(listen(fd, 4) == 0)
                do {
                    try await app.checkTCP(cli, .unused)
                    Issue.record("The fixture accepted an occupied port")
                } catch {
                    #expect(String(describing: error).contains("fixture port already in use"))
                }
                try await app.checkTCP(cli, .ready)
                do {
                    try await app.checkTCP(cli, .refused)
                    Issue.record("The refusal probe accepted a listening port")
                } catch {
                    #expect(
                        String(describing: error).contains(
                            "stopped endpoint did not return ECONNREFUSED"
                        )
                    )
                }
                // Each listening-port probe should have queued exactly one connection.
                try #require(fcntl(fd, F_SETFL, O_NONBLOCK) == 0)
                for _ in 0..<3 {
                    let child = accept(fd, nil, nil)
                    try #require(child >= 0)
                    _ = close(child)
                }
                let extra = accept(fd, nil, nil)
                let code = errno
                if extra >= 0 { _ = close(extra) }
                #expect(extra == -1 && (code == EWOULDBLOCK || code == EAGAIN))
            }
            try #require(close(fd) == 0)
            listenerOpen = false
            try await WendyE2ESession.with(.current) { cli in
                try await app.checkTCP(cli, .refused)
            }
        }
    }
#endif
