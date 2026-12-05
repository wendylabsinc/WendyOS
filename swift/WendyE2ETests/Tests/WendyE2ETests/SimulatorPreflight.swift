#if os(macOS) || os(Linux)
    import Foundation
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    extension SimulatorStorage {
        static func requireHost(system: String, machine: String, uid: uid_t, optIn: String?) throws
        {
            guard system == "Linux", machine == "aarch64", uid != 0, optIn == "true" else {
                throw AppTerminalError(
                    "Simulator requires the opted-in non-root Linux arm64 fixture"
                )
            }
        }

        static func requireCapacity(
            freeBytes: UInt64,
            availableKiB: UInt64,
            firmwareBytes: UInt64,
            emulator: String?
        ) throws {
            guard freeBytes >= 10 << 30 else {
                throw AppTerminalError("Simulator requires 10 GiB of free disk")
            }
            guard availableKiB >= 6 << 20 else {
                throw AppTerminalError("Simulator requires 6 GiB of available memory")
            }
            guard firmwareBytes == 64 << 20, emulator != nil else {
                throw AppTerminalError("Missing simulator firmware or emulator")
            }
        }

        /// Keep the first listener open while probing the second, including its listen call.
        static func requirePorts(
            _ ports: [UInt16],
            rangeText: String,
            startListening: (Int32) -> Int32 = { listen($0, Int32(SOMAXCONN)) }
        ) throws {
            let bounds = rangeText.split(whereSeparator: \.isWhitespace)
            guard bounds.count == 2, let low = UInt16(bounds[0]), let high = UInt16(bounds[1]),
                low <= high
            else { throw AppTerminalError("Invalid kernel ephemeral port range") }
            var held: [Int32] = []
            defer { for fd in held.reversed() { _ = close(fd) } }
            for port in ports {
                guard !(low...high).contains(port) else {
                    throw AppTerminalError("Simulator forward is in the ephemeral range")
                }
                #if os(Linux)
                    let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                #else
                    let fd = socket(AF_INET, SOCK_STREAM, 0)
                #endif
                guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                held.append(fd)
                var one: Int32 = 1
                guard
                    setsockopt(
                        fd,
                        SOL_SOCKET,
                        SO_REUSEADDR,
                        &one,
                        socklen_t(MemoryLayout<Int32>.size)
                    ) == 0
                else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                var address = sockaddr_in()
                address.sin_family = sa_family_t(AF_INET)
                address.sin_port = port.bigEndian
                let result = withUnsafePointer(to: &address) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                guard result == 0, startListening(fd) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
            }
        }

        #if os(Linux)
            static func requireForwards() throws {
                try requirePorts(
                    [25151, 25152],
                    rangeText: String(
                        contentsOfFile: "/proc/sys/net/ipv4/ip_local_port_range",
                        encoding: .ascii
                    )
                )
            }

            func preflight() throws {
                var host = utsname()
                guard uname(&host) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                let machine = withUnsafeBytes(of: host.machine) {
                    String(decoding: $0.prefix(while: { $0 != 0 }), as: UTF8.self)
                }
                let system = withUnsafeBytes(of: host.sysname) {
                    String(decoding: $0.prefix(while: { $0 != 0 }), as: UTF8.self)
                }
                try Self.requireHost(
                    system: system,
                    machine: machine,
                    uid: getuid(),
                    optIn: ProcessInfo.processInfo.environment["WENDY_E2E_SIMULATOR"]
                )
                try Self.requireForwards()
                var fs = statvfs()
                guard statvfs(root.deletingLastPathComponent().path, &fs) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                let meminfo = try String(contentsOfFile: "/proc/meminfo", encoding: .ascii)
                guard
                    let line = meminfo.split(separator: "\n").first(where: {
                        $0.hasPrefix("MemAvailable:")
                    })
                else {
                    throw AppTerminalError("Missing kernel MemAvailable")
                }
                let fields = line.split(whereSeparator: \.isWhitespace)
                guard fields.count == 3, fields[0] == "MemAvailable:", fields[2] == "kB",
                    let kib = UInt64(fields[1])
                else {
                    throw AppTerminalError("Invalid kernel MemAvailable")
                }
                let attributes = try FileManager.default.attributesOfItem(
                    atPath: URL(fileURLWithPath: "/usr/share/AAVMF/AAVMF_CODE.fd")
                        .resolvingSymlinksInPath().path
                )
                guard let size = attributes[.size] as? NSNumber else {
                    throw AppTerminalError("Missing AAVMF size")
                }
                try Self.requireCapacity(
                    freeBytes: UInt64(fs.f_bavail) * UInt64(fs.f_frsize),
                    availableKiB: kib,
                    firmwareBytes: size.uint64Value,
                    emulator: DevCloudPrivateStore.tool(
                        "qemu-system-aarch64",
                        on: ProcessInfo.processInfo.environment["PATH"] ?? ""
                    )
                )
            }
        #endif
    }
#endif
