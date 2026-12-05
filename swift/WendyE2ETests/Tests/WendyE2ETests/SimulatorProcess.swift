#if os(Linux)
    import CLinuxSimulator
    import CoreFoundation
    import Foundation
    import Glibc
    #if canImport(CDispatch)
        import CDispatch
    #endif

    /// Pin the kernel process before inspecting procfs. Delivery and exit
    /// observation use the same descriptor even if a numeric PID is recycled.
    final class SimulatorProcess {
        struct Birth: Equatable, Codable {
            let pid: Int32
            let ticks: UInt64

            init(pid: Int32, ticks: UInt64) {
                self.pid = pid
                self.ticks = ticks
            }

            init(from decoder: any Decoder) throws {
                var values = try decoder.unkeyedContainer()
                pid = try values.decode(Int32.self)
                let value = try values.decode(String.self)
                guard let ticks = UInt64(value), value == String(ticks), values.isAtEnd else {
                    throw AppTerminalError("Invalid simulator process receipt")
                }
                self.ticks = ticks
            }

            func encode(to encoder: any Encoder) throws {
                var values = encoder.unkeyedContainer()
                try values.encode(pid)
                try values.encode(String(ticks))
            }
        }

        struct State: Decodable {
            let pid: Int32
            let mac, netMode: String
            let agentPort: Int
        }
        let birth: Birth
        private let fd: Int32

        init(pid: Int32, storage: SimulatorStorage, mac: String) throws {
            guard pid > 1 else { throw AppTerminalError("Invalid QEMU PID") }
            let handle = simulator_pidfd_open(pid)
            guard handle >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            do {
                let proc = "/proc/\(pid)"
                var owner = stat()
                var actual = stat()
                var expected = stat()
                let path = ProcessInfo.processInfo.environment["PATH"] ?? ""
                guard let binary = DevCloudPrivateStore.tool("qemu-system-aarch64", on: path),
                    stat(proc, &owner) == 0, owner.st_uid == getuid(),
                    stat(proc + "/exe", &actual) == 0, stat(binary, &expected) == 0,
                    actual.st_dev == expected.st_dev, actual.st_ino == expected.st_ino
                else { throw AppTerminalError("QEMU process owner or executable changed") }
                let args = try Self.arguments(pid)
                guard let option = args.firstIndex(of: Data("-name".utf8)), option + 1 < args.count,
                    args[option + 1] == Data(storage.name.utf8),
                    args.contains(storage.driveArgument),
                    args.contains(Data("virtio-net-pci,netdev=net0,mac=\(mac)".utf8))
                else {
                    throw AppTerminalError("QEMU does not own the expected machine, disk and MAC")
                }
                birth = try Birth(pid: pid, ticks: HTTPAppFixture.taskStartTicks(Int(pid)))
                guard try !Self.exited(handle, milliseconds: 0) else {
                    throw AppTerminalError("QEMU exited during inspection")
                }
            } catch {
                _ = close(handle)
                throw error
            }
            fd = handle
        }

        deinit { _ = close(fd) }

        static func arguments(_ pid: Int32) throws -> [Data] {
            let descriptor = open("/proc/\(pid)/cmdline", O_RDONLY | O_CLOEXEC)
            guard descriptor >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
            defer { try? handle.close() }
            return try (handle.readToEnd() ?? Data()).split(separator: 0).map { Data($0) }
        }

        private static func exited(_ descriptor: Int32, milliseconds: Int32) throws -> Bool {
            var entry = pollfd(fd: descriptor, events: Int16(POLLIN), revents: 0)
            let count = poll(&entry, 1, milliseconds)
            if count == 0 { return false }
            guard count == 1, entry.revents & Int16(POLLIN) != 0 else {
                throw AppTerminalError("Cannot observe original QEMU exit")
            }
            return true
        }

        func exited(milliseconds: Int32) throws -> Bool {
            try Self.exited(fd, milliseconds: milliseconds)
        }

        func terminateOwned() throws {
            guard simulator_pidfd_signal(fd, SIGKILL) == 0, try exited(milliseconds: 5_000) else {
                throw AppTerminalError("Could not stop the verified QEMU process")
            }
        }
    }

    extension SimulatorStorage {
        var driveArgument: Data { Data("file=\(disk.path),if=none,format=raw,id=hd0".utf8) }
        var processReceipt: URL { root.appendingPathComponent("qemu-process.json") }

        private func exists(_ url: URL) throws -> Bool {
            var info = stat()
            if lstat(url.path, &info) == 0 { return true }
            guard errno == ENOENT else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            return false
        }

        func hasQMPSocket() throws -> Bool {
            var info = stat()
            guard lstat(machine.appendingPathComponent("qmp.sock").path, &info) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            return info.st_mode & mode_t(Glibc.S_IFMT) == mode_t(Glibc.S_IFSOCK)
        }

        func runLocked() throws -> Bool {
            let fd = open(
                machine.appendingPathComponent("run.lock").path,
                O_RDONLY | O_NOFOLLOW | O_CLOEXEC
            )
            guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            defer { _ = close(fd) }
            if flock(fd, LOCK_SH | LOCK_NB) == 0 { return false }
            guard errno == EWOULDBLOCK else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            return true
        }

        func emulatorPIDs() throws -> [Int32] {
            let drive = driveArgument
            var matches: [Int32] = []
            for name in try FileManager.default.contentsOfDirectory(atPath: "/proc") {
                guard let pid = Int32(name), pid > 0 else { continue }
                var info = stat()
                guard stat("/proc/" + name, &info) == 0 else {
                    if errno == ENOENT || errno == ESRCH { continue }
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                guard info.st_uid == getuid() else { continue }
                do {
                    if try SimulatorProcess.arguments(pid).contains(drive) { matches.append(pid) }
                } catch let error as POSIXError where error.code == .ENOENT || error.code == .ESRCH
                {
                    continue
                }
            }
            return matches.sorted()
        }

        func cleanup(work: String) throws {
            guard try exists(root) else { return }
            try requireOwner(work: work)
            struct RecordedState: Decodable { let pid: Int32 }
            struct Machine: Decodable { let mac: String }
            let decoder = JSONDecoder()
            for pid in try emulatorPIDs() {
                let mac = try decoder.decode(Machine.self, from: Data(contentsOf: metadataFile)).mac
                let child = try SimulatorProcess(pid: pid, storage: self, mac: mac)
                if try exists(processReceipt) {
                    let receipt = try decoder.decode(
                        SimulatorProcess.Birth.self,
                        from: Data(contentsOf: processReceipt)
                    )
                    guard child.birth == receipt else {
                        throw AppTerminalError("QEMU PID or birth differs from receipt")
                    }
                } else {
                    let state = machine.appendingPathComponent("state.json")
                    guard try runLocked(),
                        try decoder.decode(RecordedState.self, from: Data(contentsOf: state)).pid
                            == pid
                    else { throw AppTerminalError("Unreceipted QEMU lacks matching locked state") }
                }
                try child.terminateOwned()
            }
            guard try emulatorPIDs().isEmpty else {
                throw AppTerminalError("QEMU still references the owned disk")
            }
            if try exists(machine.appendingPathComponent("run.lock")), try runLocked() {
                throw AppTerminalError("Simulator run lock remains held after exit")
            }
            try requireOwner(work: work)
            let files = FileManager.default
            for name in ["console.log", "console.log.prev"] {
                let source = machine.appendingPathComponent(name)
                if try exists(source) {
                    let data = try Data(contentsOf: source)
                    try data.write(
                        to: URL(fileURLWithPath: work).appendingPathComponent(name),
                        options: .atomic
                    )
                }
            }
            try files.removeItem(at: root)
        }
    }
#endif
