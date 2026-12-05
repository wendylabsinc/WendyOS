import Crypto
import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

extension BridgeAppState {
    #if os(Linux)
        private static func fail(_ message: String) -> Failure { .invalidFacts(message) }

        private static func processBirth(_ pid: Int) throws -> Int {
            guard pid > 1, let birth = Int(exactly: try HTTPAppFixture.taskStartTicks(pid)) else {
                throw fail("invalid process identity for \(pid)")
            }
            return birth
        }

        private static func linkTarget(_ path: String) throws -> String {
            do { return try FileManager.default.destinationOfSymbolicLink(atPath: path) } catch {
                throw fail("cannot read symlink \(path): \(error)")
            }
        }

        private static func descriptorTarget(_ path: String) throws -> String? {
            do { return try FileManager.default.destinationOfSymbolicLink(atPath: path) } catch {
                let underlying = error as NSError
                if (underlying.domain == NSPOSIXErrorDomain && underlying.code == Int(ENOENT))
                    || (underlying.domain == NSCocoaErrorDomain
                        && underlying.code == CocoaError.fileReadNoSuchFile.rawValue)
                {
                    return nil
                }
                throw fail("cannot read descriptor symlink \(path): \(underlying)")
            }
        }

        private static func waitForListener(
            _ service: ManagedNetworkObservation.Service,
            port: Int,
            timeout: Duration = .seconds(5)
        ) async throws -> [String: Any] {
            let namespace = try ManagedNetworkObservation.namespaceInode(service.pid, "net")
            let deadline = ContinuousClock.now.advanced(by: timeout)
            let portHex = String(format: "%04X", port)
            while ContinuousClock.now < deadline {
                try #require(try processBirth(service.pid) == service.birth)
                try #require(
                    try ManagedNetworkObservation.namespaceInode(service.pid, "net") == namespace
                )
                let lines = try String(
                    contentsOfFile: "/proc/\(service.pid)/net/tcp",
                    encoding: .utf8
                )
                .split(whereSeparator: \.isNewline).dropFirst()
                var listenerInodes: Set<String> = []
                for line in lines {
                    let fields = line.split(whereSeparator: \.isWhitespace)
                    if fields.count > 9, fields[1] == "00000000:\(portHex)", fields[3] == "0A" {
                        listenerInodes.insert("socket:[\(fields[9])]")
                    }
                }
                for fd in try FileManager.default.contentsOfDirectory(
                    atPath: "/proc/\(service.pid)/fd"
                ) {
                    let path = "/proc/\(service.pid)/fd/\(fd)"
                    guard let target = try descriptorTarget(path), listenerInodes.contains(target),
                        let number = Int(fd)
                    else {
                        continue
                    }
                    try #require(try processBirth(service.pid) == service.birth)
                    try #require(
                        try ManagedNetworkObservation.namespaceInode(service.pid, "net")
                            == namespace
                    )
                    guard let inode = Int(target.dropFirst(8).dropLast()) else {
                        throw fail("invalid listener inode")
                    }
                    return ["address": "0.0.0.0", "port": port, "inode": inode, "fd": number]
                }
                try await Task.sleep(for: .milliseconds(50))
            }
            throw fail("process \(service.pid) did not own a listener on \(port)")
        }

        private static func sameFile(
            _ first: String,
            _ second: String
        ) throws -> (socket: Bool, same: Bool, inode: Int) {
            var source = stat()
            guard Glibc.stat(first, &source) == 0 else {
                if errno == ENOENT { return (false, false, 0) }
                throw fail("cannot stat \(first): \(errno)")
            }
            var destination = stat()
            guard Glibc.stat(second, &destination) == 0 else {
                if errno == ENOENT { return (false, false, 0) }
                throw fail("cannot stat \(second): \(errno)")
            }
            return (
                source.st_mode & mode_t(S_IFMT) == mode_t(S_IFSOCK),
                source.st_dev == destination.st_dev && source.st_ino == destination.st_ino,
                Int(source.st_ino)
            )
        }

        private static func errnoName(_ value: Int32) -> String {
            switch value {
            case 0: return BridgeAppState.connectResultLabel(value)
            case EINTR: return "EINTR"
            case EIO: return "EIO"
            case EACCES: return "EACCES"
            case EFAULT: return "EFAULT"
            case EINVAL: return "EINVAL"
            case EMFILE: return "EMFILE"
            case ENFILE: return "ENFILE"
            case ENOBUFS: return "ENOBUFS"
            case ENOMEM: return "ENOMEM"
            case ENOTSOCK: return "ENOTSOCK"
            case EAFNOSUPPORT: return "EAFNOSUPPORT"
            case ECONNREFUSED: return "ECONNREFUSED"
            case ECONNRESET: return "ECONNRESET"
            case EISCONN: return "EISCONN"
            case ENOTCONN: return "ENOTCONN"
            case ETIMEDOUT: return "ETIMEDOUT"
            case EHOSTUNREACH: return "EHOSTUNREACH"
            case ENETUNREACH: return "ENETUNREACH"
            case EADDRNOTAVAIL: return "EADDRNOTAVAIL"
            case EADDRINUSE: return "EADDRINUSE"
            case ENETDOWN: return "ENETDOWN"
            case EPROTONOSUPPORT: return "EPROTONOSUPPORT"
            case EINPROGRESS: return "EINPROGRESS"
            case EALREADY: return "EALREADY"
            case EAGAIN: return "EAGAIN"
            default: return BridgeAppState.connectResultLabel(value)
            }
        }

        private static func connectResult(
            address: String,
            port: Int,
            timeoutMilliseconds: Int32 = 2_000
        ) throws -> String {
            guard (1...65_535).contains(port) else {
                throw fail("invalid refusal probe port \(port)")
            }
            let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            guard fd >= 0 else { throw fail("cannot open IPv4 socket: \(errno)") }
            defer { _ = close(fd) }
            let flags = fcntl(fd, F_GETFL)
            guard flags >= 0, fcntl(fd, F_SETFL, flags | O_NONBLOCK) == 0 else {
                throw fail("cannot configure refusal probe: \(errno)")
            }
            var target = sockaddr_in()
            target.sin_family = sa_family_t(AF_INET)
            target.sin_port = in_port_t(port).bigEndian
            guard address.withCString({ inet_pton(AF_INET, $0, &target.sin_addr) }) == 1 else {
                throw fail("invalid refusal probe address \(address)")
            }
            let connected = withUnsafePointer(to: &target) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    Glibc.connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
            if connected == 0 { return BridgeAppState.connectResultLabel(connected) }
            let initial = errno
            guard initial == EINPROGRESS || initial == EALREADY else { return errnoName(initial) }
            var waiting = pollfd(fd: fd, events: Int16(POLLOUT), revents: 0)
            let ready = poll(&waiting, 1, timeoutMilliseconds)
            guard ready > 0 else { return ready == 0 ? "EINPROGRESS" : errnoName(errno) }
            var error: Int32 = 0
            var size = socklen_t(MemoryLayout<Int32>.size)
            guard getsockopt(fd, SOL_SOCKET, SO_ERROR, &error, &size) == 0 else {
                return errnoName(errno)
            }
            return errnoName(error)
        }

        static func collectFacts(
            _ cli: WendyE2ESession,
            app: String,
            mode: Mode
        ) async throws -> Data {
            let pids = try await ManagedNetworkObservation.servicePIDs(
                cli,
                app: app,
                services: ["web"]
            )
            let pid = try #require(pids["web"], "missing web task PID")
            let service = try await ManagedNetworkObservation.serviceNetwork(
                cli,
                app: app,
                service: "web",
                pid: pid,
                bridgeInternet: true
            )
            let row = service.row
            let rules = try await ManagedNetworkObservation.command(
                cli,
                "iptables",
                ["-t", "filter", "-S", "WENDY-BRIDGE-INTERNET"]
            )
            let listener = try await waitForListener(service, port: 8080)
            let root = "/proc/\(service.pid)/root"
            var bus: Any = NSNull()
            var route: Any = NSNull()
            if mode == .avahi {
                let key = String(
                    SHA256.hash(data: Data((app + "_web").utf8))
                        .map { String(format: "%02x", $0) }.joined().prefix(40)
                )
                let state = "/run/wendy/avahi/\(key)"
                let socket = try sameFile(
                    "\(root)/var/run/dbus/system_bus_socket",
                    "\(state)/proxy/system_bus_socket"
                )
                bus = ["isSocket": socket.socket, "sameFile": socket.same, "inode": socket.inode]
            } else {
                let value = try await ManagedNetworkObservation.command(
                    cli,
                    "nsenter",
                    [
                        "-t", String(service.pid), "-n", "ip", "-j", "-4", "route", "get",
                        "192.0.2.2",
                    ]
                )
                route = try JSONSerialization.jsonObject(with: Data(value.utf8))
            }

            let addresses =
                mode == .egress
                ? ["127.0.0.1", service.gateway, "192.0.2.1"]
                : ["127.0.0.1", service.gateway]
            let probes: [[String: Any]] = try addresses.map {
                ["address": $0, "port": 8080, "result": try connectResult(address: $0, port: 8080)]
            }
            let listeners = try await ManagedNetworkObservation.command(
                cli,
                "ss",
                ["-H", "-lnt", "sport = :8080"]
            )
            let payload = try Data(
                contentsOf: URL(fileURLWithPath: "\(root)/tmp/bridge-file/payload.bin")
            )
            let facts: [String: Any] = [
                "row": row, "rules": rules, "listener": listener, "bus": bus,
                "route": route, "probes": probes, "hostListeners": listeners,
                "payloadSHA256": SHA256.hash(data: payload).map { String(format: "%02x", $0) }
                    .joined(),
            ]
            return try JSONSerialization.data(
                withJSONObject: facts,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
        }
    #else
        static func collectFacts(
            _ cli: WendyE2ESession,
            app: String,
            mode: Mode
        ) async throws -> Data {
            throw Failure.invalidFacts("bridge app observation requires a Linux CLI host")
        }
    #endif
}
