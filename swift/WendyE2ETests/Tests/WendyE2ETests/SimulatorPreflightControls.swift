#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    struct SimulatorPreflightControls {
        @Test func requiresExactHostAndReleasePrerequisites() throws {
            try SimulatorStorage.requireHost(
                system: "Linux",
                machine: "aarch64",
                uid: 501,
                optIn: "true"
            )
            for (os, cpu, uid, opt) in [
                ("Darwin", "aarch64", 501, "true"), ("Linux", "x86_64", 501, "true"),
                ("Linux", "aarch64", 0, "true"), ("Linux", "aarch64", 501, "false"),
            ] {
                #expect(throws: AppTerminalError.self) {
                    try SimulatorStorage.requireHost(
                        system: os,
                        machine: cpu,
                        uid: uid_t(uid),
                        optIn: opt
                    )
                }
            }
            let disk: UInt64 = 10 << 30
            let memory: UInt64 = 6 << 20
            let firmware: UInt64 = 64 << 20
            try SimulatorStorage.requireCapacity(
                freeBytes: disk,
                availableKiB: memory,
                firmwareBytes: firmware,
                emulator: "/usr/bin/qemu-system-aarch64"
            )
            for (bytes, kib, size, exe) in [
                (disk - 1, memory, firmware, "/qemu"), (disk, memory - 1, firmware, "/qemu"),
                (disk, memory, firmware - 1, "/qemu"), (disk, memory, firmware + 1, "/qemu"),
                (disk, memory, firmware, nil),
            ] {
                #expect(throws: AppTerminalError.self) {
                    try SimulatorStorage.requireCapacity(
                        freeBytes: bytes,
                        availableKiB: kib,
                        firmwareBytes: size,
                        emulator: exe
                    )
                }
            }
        }

        @Test func holdsBothWildcardListenersAndReleasesOnFailure() throws {
            // Ask the kernel for two distinct unused ports. Inspect actual bound sockets.
            var ports: [UInt16] = []
            var listenerError: Int32?
            try SimulatorStorage.requirePorts([0, 0], rangeText: "1 65535") { fd in
                var addr = sockaddr_in()
                var length = socklen_t(MemoryLayout.size(ofValue: addr))
                let status = withUnsafeMutablePointer(to: &addr) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        getsockname(fd, $0, &length)
                    }
                }
                guard status == 0, addr.sin_addr.s_addr == 0 else { return -1 }
                ports.append(UInt16(bigEndian: addr.sin_port))
                guard listen(fd, 1) == 0 else { return -1 }
                if ports.count == 2 {
                    do { try SimulatorStorage.requirePorts([ports[0]], rangeText: "0 0") } catch let
                        error as POSIXError
                    { listenerError = error.code.rawValue } catch { return -1 }
                }
                return 0
            }
            try #require(ports.count == 2 && Set(ports).count == 2)
            #expect(listenerError == EADDRINUSE)
            for port in ports {
                #expect(throws: AppTerminalError.self) {
                    try SimulatorStorage.requirePorts(ports, rangeText: "\(port) \(port)")
                }
            }
            #expect(throws: POSIXError.self) {
                try SimulatorStorage.requirePorts([ports[0], ports[0]], rangeText: "0 0")
            }
            var started = 0
            #expect(throws: POSIXError.self) {
                try SimulatorStorage.requirePorts(ports, rangeText: "0 0") { fd in
                    started += 1
                    if started == 2 {
                        errno = EIO
                        return -1
                    }
                    return listen(fd, 1)
                }
            }
            #expect(started == 2)
            try SimulatorStorage.requirePorts(ports, rangeText: "0 0")
        }
        @Test func preservesAnExistingLoopbackListener() throws {
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #else
                let fd = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            try #require(fd >= 0)
            defer { _ = close(fd) }
            var one: Int32 = 1
            try #require(
                setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, socklen_t(MemoryLayout<Int32>.size))
                    == 0
            )
            var addr = sockaddr_in()
            addr.sin_family = sa_family_t(AF_INET)
            addr.sin_addr.s_addr = UInt32(INADDR_LOOPBACK).bigEndian
            var length = socklen_t(MemoryLayout<sockaddr_in>.size)
            let assigned = withUnsafeMutablePointer(to: &addr) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    bind(fd, $0, length) == 0 && listen(fd, 1) == 0
                        && getsockname(fd, $0, &length) == 0
                }
            }
            try #require(assigned)
            let port = UInt16(bigEndian: addr.sin_port)
            #if os(Linux)
                #expect(throws: POSIXError(.EADDRINUSE)) {
                    try SimulatorStorage.requirePorts([port], rangeText: "0 0")
                }
            #else
                try SimulatorStorage.requirePorts([port], rangeText: "0 0")
            #endif
            #if os(Linux)
                let client = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #else
                let client = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            try #require(client >= 0)
            defer { _ = close(client) }
            let connected = withUnsafePointer(to: &addr) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(client, $0, length) }
            }
            try #require(connected == 0)
            var waiting = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
            let ready = poll(&waiting, 1, 1000)
            try #require(ready == 1 && waiting.revents & Int16(POLLIN) != 0)
            let accepted = accept(fd, nil, nil)
            try #require(accepted >= 0)
            _ = close(accepted)
        }
    }
#endif
