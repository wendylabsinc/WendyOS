#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    #if os(Linux)
        #if canImport(CDispatch)
            import CDispatch
        #endif
        import Glibc
        import CoreFoundation
    #elseif os(macOS)
        import Darwin
    #endif

    extension LocalChatRuntime {
        func stop(_ pin: Pin, with number: Int32, label: String, grace: Double = 10) async throws {
            if try !exited(pin) { try signal(pin, number, allowExited: true) }
            let deadline = ContinuousClock.now.advanced(by: .seconds(grace))
            while try !exited(pin), .now < deadline { try await Task.sleep(for: .milliseconds(25)) }
            let escalated = try !exited(pin)
            if escalated { try signal(pin, SIGKILL, allowExited: true) }
            let exit = try await pin.launcher.wait(deadline: .now.advanced(by: .seconds(5)))
            try await pin.launcher.cleanup()
            try save(
                label + ".reaped.json",
                [
                    "pid": pin.pid, "launcherPID": exit.pid,
                    "exit": exit.code, "signal": exit.signal, "timedOut": exit.timedOut,
                    "escalated": escalated,
                ]
            )
            try LocalChatWire.require(try exited(pin), "Pinned role did not exit")
            try LocalChatWire.require(
                !escalated && exit.isSuccess,
                "Role did not stop normally: " + label
            )
            try LocalChatWire.require(close(pin.descriptor) == 0, "Could not close role pidfd")
            pins.removeAll { $0.descriptor == pin.descriptor }
        }

        func stopUnit() async throws {
            guard unitStarted else { return }
            let ownership = try await checked(
                "/usr/bin/systemctl",
                ["show", unit, "--property=Environment"]
            )
            try LocalChatWire.require(
                ownership.stdout.contains("LOCAL_CHAT_OWNER=" + nonce),
                "Refusing to stop a unit with different ownership"
            )
            let stopped = try await command("/usr/bin/systemctl", ["stop", unit], timeout: 30)
            try save(
                "namespace-stop.json",
                [
                    "status": stopped.status.description, "stdout": stopped.stdout,
                    "stderr": stopped.stderr, "timedOut": stopped.timedOut,
                ]
            )
            try stopped.requireSuccess()
            try await requireUnitGone()
            unitStarted = false
        }

        func closeNamespaceDescriptors() throws {
            var failures: [String] = []
            for (name, fd) in namespaceDescriptors {
                if close(fd) != 0 { failures.append("close namespace \(name): \(errno)") }
            }
            namespaceDescriptors = [:]
            if !failures.isEmpty {
                throw LocalChatWire.Failure(description: failures.joined(separator: "; "))
            }
        }

        func requireNamespaceGone() async throws {
            for (name, value) in namespaceIDs {
                guard let start = value.firstIndex(of: "["), let end = value.lastIndex(of: "]")
                else {
                    throw LocalChatWire.Failure(description: "Malformed namespace identity")
                }
                let number = String(value[value.index(after: start)..<end])
                let result = try await checked("/usr/bin/lsns", ["-t", name, "-n", "-o", "NS"])
                let values = result.stdout.split(whereSeparator: { $0.isWhitespace })
                try LocalChatWire.require(
                    !values.isEmpty && values.allSatisfy { $0.allSatisfy(\.isNumber) }
                        && !values.contains(Substring(number)),
                    "Owned chat namespace survived cleanup"
                )
            }
        }

        /// Cleanup is awaited but deliberately independent of the cancelled scenario task.
        func finish() async throws {
            let cleanup = Task.detached { try await self.finishUncancelled() }
            try await cleanup.value
        }

        func finishUncancelled() async throws {
            var failures: [String] = []
            if observedWire != nil && unitStarted {
                do { try await finishProvider() } catch {
                    failures.append("provider observation: \(error)")
                }
            }
            for process in processes.reversed() {
                do { try await process.cleanup() } catch {
                    failures.append("process cleanup: \(error)")
                }
            }
            // Keep real provider diagnostics on failure as well as on completed turns.
            for (name, pin) in [("ollama.log", providerServer), ("tcpdump.log", providerCapture)] {
                if let pin {
                    do {
                        try Data(try await pin.launcher.stdoutSnapshot()).write(
                            to: directory.appendingPathComponent(name)
                        )
                    } catch { failures.append("provider log preservation: \(error)") }
                }
            }
            do { try await stopUnit() } catch { failures.append("unit cleanup: \(error)") }
            if namespaceDescriptors["mnt"] != nil && coverageReady && !nativeExported {
                do { try await exportNative(requireClient: false) } catch {
                    failures.append("partial native preservation: \(error)")
                }
            }
            for pin in pins {
                do {
                    try LocalChatWire.require(try exited(pin), "Pinned role survived its unit")
                } catch { failures.append(String(describing: error)) }
                if close(pin.descriptor) != 0 { failures.append("close pidfd: \(errno)") }
            }
            pins = []
            do { try closeNamespaceDescriptors() } catch {
                failures.append(String(describing: error))
            }
            do {
                try await requireUnitGone()
                try await requireNamespaceGone()
                try await requireRolesDrained()
            } catch { failures.append("owned-state audit: \(error)") }
            // Never retire an unproven live root. Preserve it for exact reconciliation.
            var roleInfo = stat()
            let roleExists = lstat(roles.path, &roleInfo) == 0
            if !roleExists && errno != ENOENT {
                failures.append("role retirement observation: \(errno)")
            }
            if failures.isEmpty && roleExists {
                #if os(Linux)
                    let isDirectory = roleInfo.st_mode & Glibc.S_IFMT == Glibc.S_IFDIR
                #else
                    let isDirectory = roleInfo.st_mode & Darwin.S_IFMT == Darwin.S_IFDIR
                #endif
                try LocalChatWire.require(
                    isDirectory,
                    "Refusing non-directory role retirement"
                )
                try LocalChatWire.require(
                    roles.path == roles.resolvingSymlinksInPath().path
                        && roles.deletingLastPathComponent().path == directory.path,
                    "Refusing redirected role retirement"
                )
                try FileManager.default.removeItem(at: roles)
            }
            try save(
                "cleanup.json",
                [
                    "failures": failures, "unitGone": !unitStarted,
                    "rolesRetired": failures.isEmpty,
                ]
            )
            if !failures.isEmpty {
                throw LocalChatWire.Failure(description: failures.joined(separator: "; "))
            }
        }

        func readProc(_ path: String, limit: Int = 1 << 20) throws -> Data? {
            let fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW)
            if fd < 0 && [ENOENT, ESRCH].contains(errno) { return nil }
            try LocalChatWire.require(fd >= 0, "Could not read process inventory: " + path)
            defer { close(fd) }
            var bytes = Data()
            var buffer = [UInt8](repeating: 0, count: 8192)
            while true {
                #if os(Linux)
                    let count = Glibc.read(fd, &buffer, buffer.count)
                #else
                    let count = Darwin.read(fd, &buffer, buffer.count)
                #endif
                if count == 0 { return bytes }
                if count < 0 && errno == EINTR { continue }
                try LocalChatWire.require(
                    count >= 0 && bytes.count + count <= limit,
                    "Invalid process inventory read"
                )
                bytes.append(contentsOf: buffer.prefix(count))
            }
        }

        func linkIfPresent(_ path: String) throws -> String? {
            var bytes = [CChar](repeating: 0, count: 8192)
            let count = readlink(path, &bytes, bytes.count)
            if count < 0 && [ENOENT, ESRCH].contains(errno) { return nil }
            try LocalChatWire.require(
                count >= 0 && count < bytes.count,
                "Could not observe process path: " + path
            )
            return String(
                decoding: bytes.prefix(count).map { UInt8(bitPattern: $0) },
                as: UTF8.self
            )
        }

        func requireRolesDrained() async throws {
            for process in try FileManager.default.contentsOfDirectory(atPath: "/proc")
            where process.allSatisfy(\.isNumber) {
                let base = "/proc/" + process
                guard let data = try readProc(base + "/status") else { continue }
                let lines = String(decoding: data, as: UTF8.self).split(separator: "\n")
                let uidLines = lines.filter { $0.hasPrefix("Uid:") }
                try LocalChatWire.require(uidLines.count == 1, "Missing process UID inventory")
                let uids = uidLines[0].split(whereSeparator: { $0.isWhitespace }).dropFirst()
                try LocalChatWire.require(
                    !uids.contains("45191") && !uids.contains("45192"),
                    "Chat role UID is still running"
                )
                guard let mountinfo = try readProc(base + "/mountinfo") else { continue }
                try LocalChatWire.require(
                    mountinfo.range(of: Data(roles.path.utf8)) == nil,
                    "Role mount still referenced"
                )
                var targets = [base + "/cwd", base + "/root", base + "/exe"]
                do {
                    targets += try FileManager.default.contentsOfDirectory(atPath: base + "/fd").map
                    {
                        base + "/fd/" + $0
                    }
                } catch {
                    if FileManager.default.fileExists(atPath: base) { throw error }
                    continue
                }
                for path in targets {
                    if let target = try linkIfPresent(path) {
                        try LocalChatWire.require(
                            target != roles.path && !target.hasPrefix(roles.path + "/"),
                            "Role file still referenced: " + path
                        )
                    }
                }
            }
        }

        /// Export only actual Go runtime products while the private tmpfs is still mounted.
        func exportNative(requireClient: Bool) async throws {
            let source = roles.appendingPathComponent("client/tmp/coverage").path
            let inventory = try await insideMount(
                "/usr/bin/find",
                [source, "-mindepth", "1", "-maxdepth", "1", "-printf", "%f\t%y\t%n\t%U\n"]
            )
            let pattern =
                #"^(?:covmeta\.[0-9a-f]{32}|covcounters\.[0-9a-f]{32}\.\d+\.\d+|invocation\.\d+\.\d+)$"#
            var names: [String] = []
            for line in inventory.stdout.split(separator: "\n") {
                let fields = line.split(separator: "\t", omittingEmptySubsequences: false)
                try LocalChatWire.require(
                    fields.count == 4 && fields[1] == "f" && fields[2] == "1"
                        && fields[3] == "45192",
                    "Unexpected native file type/owner/link count"
                )
                let name = String(fields[0])
                try LocalChatWire.require(
                    name.range(of: pattern, options: .regularExpression) != nil,
                    "Unexpected native filename"
                )
                names.append(name)
                if let destination = cli.env["GOCOVERDIR"], !destination.isEmpty {
                    let file = URL(fileURLWithPath: destination).appendingPathComponent(name)
                    let fd = open(
                        file.path,
                        O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC,
                        0o600
                    )
                    try LocalChatWire.require(
                        fd >= 0,
                        "Native export would replace an existing path"
                    )
                    let output = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
                    let arguments =
                        try mountArguments() + ["--", "/usr/bin/cat", "--", source + "/" + name]
                    let process = try await cli.startProcess(
                        executable: "/usr/bin/nsenter",
                        arguments: arguments,
                        environment: ["PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"],
                        timeoutSeconds: 30,
                        transcriptLimit: 64 << 20,
                        recording: .privateCommand
                    )
                    processes.append(process)
                    while let bytes = try await process.readStdout(
                        deadline: .now.advanced(by: .seconds(30))
                    ) { try output.write(contentsOf: bytes) }
                    let exit = try await process.wait(deadline: .now.advanced(by: .seconds(5)))
                    try await process.cleanup()
                    try output.close()
                    try LocalChatWire.require(exit.isSuccess, "Native export read failed")
                }
            }
            if requireClient && cli.env["GOCOVERDIR"]?.isEmpty == false {
                for prefix in ["invocation.1.", "covcounters.", "covmeta."] {
                    try LocalChatWire.require(
                        names.contains { $0.hasPrefix(prefix) },
                        "Missing client native output: " + prefix
                    )
                }
            }
            try save(
                "native-export.json",
                ["names": names.sorted(), "requiredClient": requireClient]
            )
            nativeExported = true
        }
    }

#endif
