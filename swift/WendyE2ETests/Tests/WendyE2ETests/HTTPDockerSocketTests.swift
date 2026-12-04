#if os(Linux)
    import Foundation
    import Glibc
    import Testing

    @Suite struct HTTPDockerSocketTests {
        @Test func verifiesConnectedPeerAndRefusesMissingOrDifferentNamespace() throws {
            let root = URL(fileURLWithPath: "/tmp").appendingPathComponent(UUID().uuidString)
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? FileManager.default.removeItem(at: root) }
            let path = root.appendingPathComponent("sock").path
            #expect(throws: AppTerminalError.self) { try HTTPDockerSocket.verify(path: path) }
            let fd = socket(AF_UNIX, Int32(SOCK_STREAM.rawValue | SOCK_CLOEXEC.rawValue), 0)
            try #require(fd >= 0)
            defer { _ = close(fd) }
            var address = sockaddr_un()
            address.sun_family = sa_family_t(AF_UNIX)
            withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: path.utf8) }
            let bound = withUnsafePointer(to: &address) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            try #require(bound == 0 && listen(fd, 8) == 0)
            try HTTPDockerSocket.verify(path: path)
            #expect(throws: AppTerminalError.self) {
                try HTTPDockerSocket.verify(
                    path: path,
                    namespace: root.appendingPathComponent("absent").path
                )
            }
            do {
                try HTTPDockerSocket.verify(path: path, namespace: "/proc/self/ns/net")
                Issue.record("Accepted a different namespace inode for the socket peer")
            } catch {
                #expect(String(describing: error).contains("different mount namespace"))
            }
            // Hold one pending client in a zero-backlog queue. A second connect
            // must return within the fixture deadline even if Docker never accepts.
            while true {
                var poller = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
                guard poll(&poller, 1, 0) > 0 else { break }
                let pending = accept(fd, nil, nil)
                try #require(pending >= 0)
                _ = close(pending)
            }
            try #require(listen(fd, 0) == 0)
            let client = socket(AF_UNIX, Int32(SOCK_STREAM.rawValue | SOCK_CLOEXEC.rawValue), 0)
            try #require(client >= 0)
            defer { _ = close(client) }
            let ready = withUnsafePointer(to: &address) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    connect(client, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            try #require(ready == 0)
            let start = ContinuousClock.now
            do {
                try HTTPDockerSocket.verify(path: path)
                Issue.record("Accepted a saturated socket")
            } catch {
                #expect(String(describing: error).contains("Connect Docker socket errno"))
                let elapsed = start.duration(to: .now)
                #expect(elapsed >= .seconds(2) && elapsed < .seconds(10))
            }

        }
    }
#endif
