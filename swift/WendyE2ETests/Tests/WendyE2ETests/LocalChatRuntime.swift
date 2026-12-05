#if os(Linux) || os(macOS)
    import CLocalChatPlatform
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

    /// Scenario-owned isolation and processes for the real, sealed local CPU provider.
    actor LocalChatRuntime {
        struct Pin: Sendable {
            let pid: Int32
            let descriptor: Int32
            let launcher: WendyE2ELiveProcess
            let executable: String
        }

        let cli: WendyE2ESession
        let directory: URL
        let roles: URL
        let kind: LocalChatFixture.Turn
        let unit: String
        let nonce: String
        let runner: String
        var unitStarted = false
        var nativeExported = false
        var coverageReady = false
        var providerServer: Pin?
        var providerCapture: Pin?
        var modelSeal: Data?
        var observedWire: Data?
        var wireParser: (@Sendable (Data) throws -> Data)?
        var namespaceDescriptors: [String: Int32] = [:]
        var namespaceIDs: [String: String] = [:]
        var processes: [WendyE2ELiveProcess] = []
        var pins: [Pin] = []

        static let model = "qwen2.5:0.5b"

        init(cli: WendyE2ESession, directory: URL, kind: LocalChatFixture.Turn) throws {
            self.cli = cli
            self.directory = directory
            self.roles = directory.appendingPathComponent("roles")
            self.kind = kind
            nonce = String(directory.lastPathComponent.dropFirst("local-chat-".count))
            try LocalChatWire.require(
                UUID(uuidString: nonce)?.uuidString.lowercased() == nonce,
                "Invalid chat owner"
            )
            unit = "wendy-local-chat-" + nonce + ".service"
            runner = try WendyE2ESession.processRunnerPath()
        }

        func command(
            _ executable: String,
            _ arguments: [String],
            timeout: Int = 20
        ) async throws -> WendyE2EShellResult {
            try await cli.run(
                executable: executable,
                arguments: arguments,
                environment: ["PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"],
                timeoutSeconds: timeout
            )
        }

        @discardableResult
        func checked(
            _ executable: String,
            _ arguments: [String],
            timeout: Int = 20
        ) async throws -> WendyE2EShellResult {
            let result = try await command(executable, arguments, timeout: timeout)
            try result.requireSuccess()
            return result
        }

        func save(_ name: String, _ value: Any) throws {
            let data = try JSONSerialization.data(
                withJSONObject: value,
                options: [.prettyPrinted, .sortedKeys, .fragmentsAllowed]
            )
            try data.write(to: directory.appendingPathComponent(name), options: .atomic)
        }

        func prepare(payload: URL, binary: URL, workspaceValue: String?) async throws {
            try LocalChatWire.require(
                WendyE2EMachineOS.current == .linux && geteuid() == 0,
                "Local CPU fixture requires the reserved root-operated Linux guest"
            )
            let platform = try await checked("/usr/bin/uname", ["-m"])
            let hostname = try await checked("/usr/bin/hostname", [])
            try LocalChatWire.require(
                platform.normalizedStdout == "aarch64\n"
                    && hostname.normalizedStdout == "lima-e2e-coverage-runtime\n",
                "Unexpected chat runtime machine"
            )
            let release = try String(contentsOfFile: "/etc/os-release", encoding: .utf8)
            try LocalChatWire.require(
                release.contains("ID=ubuntu\n") && release.contains("VERSION_ID=\"24.04\""),
                "Unexpected Linux runtime"
            )
            try await requireUnitGone()
            try await requireRolesDrained()
            let mounts = try await checked("/usr/bin/findmnt", ["-rn", "-o", "FSTYPE"])
            let types = mounts.stdout.split(whereSeparator: { $0.isWhitespace })
            try LocalChatWire.require(
                !types.isEmpty && !types.contains("virtiofs") && !types.contains("9p"),
                "Host mounts visible in chat runtime"
            )
            try LocalChatPreparation.directory(roles, mode: 0o700)
            let cli = cli
            try await LocalChatPreparation.stage(roles: roles, payload: payload, binary: binary) {
                exe,
                args,
                environment in
                try await cli.run(
                    executable: exe,
                    arguments: args,
                    environment: environment,
                    timeoutSeconds: 120
                )
            }
            try LocalChatPreparation.directory(roles.appendingPathComponent("capture"), mode: 0o700)
            if let workspaceValue {
                try LocalChatWire.require(
                    kind == .read
                        && UUID(uuidString: workspaceValue)?.uuidString.lowercased()
                            == workspaceValue,
                    "Invalid read fixture value"
                )
                try LocalChatPreparation.write(
                    Data((workspaceValue + "\n").utf8),
                    to: directory.appendingPathComponent("expected-value"),
                    mode: 0o600
                )
                try LocalChatPreparation.write(
                    Data((workspaceValue + "\n").utf8),
                    to: roles.appendingPathComponent("client/project/fixture.txt"),
                    mode: 0o444
                )
            }
            let digest = try await checked(
                "/usr/bin/sha256sum",
                [binary.path, roles.appendingPathComponent("client/bin/wendy").path]
            )
            try Data(digest.stdout.utf8).write(to: directory.appendingPathComponent("cli.sha256"))
        }

        func requireUnitGone() async throws {
            let list = try await checked(
                "/usr/bin/systemctl",
                ["list-units", "--all", "--no-legend", "--plain", unit]
            )
            try LocalChatWire.require(
                list.stdout.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                    && !FileManager.default.fileExists(
                        atPath: "/sys/fs/cgroup/system.slice/" + unit
                    ),
                "Owned chat unit has not drained"
            )
        }

        func namespaceArguments() throws -> [String] {
            try LocalChatWire.require(
                namespaceDescriptors.count == 5,
                "Private namespace was not admitted"
            )
            let names = ["net", "mnt", "pid", "ipc", "uts"]
            let options = [
                "net": "--net", "mnt": "--mount", "pid": "--pid", "ipc": "--ipc", "uts": "--uts",
            ]
            return names.map { options[$0]! + "=/proc/\(getpid())/fd/\(namespaceDescriptors[$0]!)" }
        }

        func mountArguments() throws -> [String] {
            guard let descriptor = namespaceDescriptors["mnt"] else {
                throw LocalChatWire.Failure(description: "Private mount namespace is unavailable")
            }
            return ["--mount=/proc/\(getpid())/fd/\(descriptor)"]
        }

        @discardableResult
        func insideMount(
            _ executable: String,
            _ arguments: [String],
            timeout: Int = 20
        ) async throws -> WendyE2EShellResult {
            try await checked(
                "/usr/bin/nsenter",
                try mountArguments() + ["--", executable] + arguments,
                timeout: timeout
            )
        }

        @discardableResult
        func inside(
            _ executable: String,
            _ arguments: [String],
            timeout: Int = 20
        ) async throws -> WendyE2EShellResult {
            try await checked(
                "/usr/bin/nsenter",
                try namespaceArguments() + ["--", executable] + arguments,
                timeout: timeout
            )
        }

        func openNamespace() async throws {
            try await requireUnitGone()
            let marker = "LOCAL_CHAT_OWNER=" + nonce
            let args = [
                "--unit=" + unit, "--collect", "--quiet", "--service-type=exec",
                "--setenv=" + marker,
                "-p", "CPUQuota=400%", "-p", "MemoryMax=8G", "-p", "MemorySwapMax=0", "-p",
                "TasksMax=256",
                "-p", "RuntimeMaxSec=540", "-p", "TimeoutStopSec=12", "-p",
                "KillMode=control-group",
                "/usr/bin/env", "-i", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C",
                "LOCAL_CHAT_OWNER=" + nonce,
                "/usr/bin/unshare", "--net", "--mount", "--ipc", "--uts", "--propagation",
                "private",
                "--pid", "--fork",
                "--kill-child=KILL", "--mount-proc", runner, "--local-chat-holder", nonce,
            ]
            let result = try await command("/usr/bin/systemd-run", args)
            // Even a transport failure can leave a newly created unit. Record exact ownership before requiring success.
            let ownership = try await checked(
                "/usr/bin/systemctl",
                ["show", unit, "--property=Environment,MainPID,ControlGroup"]
            )
            if ownership.stdout.contains(marker) { unitStarted = true }
            try result.requireSuccess()
            try LocalChatWire.require(unitStarted, "Systemd did not bind the chat owner")
            let fields = Dictionary(
                uniqueKeysWithValues: ownership.stdout.split(separator: "\n").compactMap {
                    line -> (String, String)? in
                    guard let equal = line.firstIndex(of: "=") else { return nil }
                    return (String(line[..<equal]), String(line[line.index(after: equal)...]))
                }
            )
            guard let leader = fields["MainPID"].flatMap(Int32.init), leader > 1 else {
                throw LocalChatWire.Failure(description: "Missing namespace holder")
            }
            try LocalChatWire.require(
                fields["ControlGroup"] == "/system.slice/" + unit,
                "Wrong namespace holder cgroup"
            )
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
            var holder: Int32?
            while .now < deadline {
                let children = try childPIDs(leader)
                try LocalChatWire.require(
                    children.count <= 1,
                    "Unexpected namespace holder children"
                )
                if let pid = children.first,
                    try FileManager.default.destinationOfSymbolicLink(atPath: "/proc/\(pid)/exe")
                        == runner
                {
                    holder = pid
                    break
                }
                try await Task.sleep(for: .milliseconds(25))
            }
            guard let holder else {
                throw LocalChatWire.Failure(
                    description: "Namespace holder did not enter its verified helper"
                )
            }
            for name in ["net", "mnt", "pid", "ipc", "uts"] {
                let path = "/proc/\(holder)/ns/" + name
                let inner = try FileManager.default.destinationOfSymbolicLink(atPath: path)
                let outer = try FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/self/ns/" + name
                )
                try LocalChatWire.require(
                    inner != outer,
                    "Chat namespace matches its outer namespace"
                )
                let fd = open(path, O_RDONLY | O_CLOEXEC)
                try LocalChatWire.require(fd >= 0, "Could not pin chat namespace")
                namespaceDescriptors[name] = fd
                namespaceIDs[name] = inner
                try Data((outer + "\n").utf8).write(
                    to: directory.appendingPathComponent("outer." + name)
                )
                try Data((inner + "\n").utf8).write(
                    to: directory.appendingPathComponent("inner." + name)
                )
            }
            try await inside("/usr/bin/hostname", ["wendy-chat-private"])
            try await inside("/usr/sbin/ip", ["link", "set", "lo", "up"])
            let links = try await inside("/usr/sbin/ip", ["-j", "link", "show"])
            let interfaces = try LocalChatWire.objects(
                JSONSerialization.jsonObject(with: Data(links.stdout.utf8))
            )
            try LocalChatWire.require(
                interfaces.compactMap { $0["ifname"] as? String } == ["lo"],
                "Chat network has more than loopback"
            )
            try Data(links.stdout.utf8).write(to: directory.appendingPathComponent("links.json"))
            for family in ["-4", "-6"] {
                let routes = try await inside(
                    "/usr/sbin/ip",
                    [family, "-j", "route", "show", "table", "all"]
                )
                for route in try LocalChatWire.objects(
                    JSONSerialization.jsonObject(with: Data(routes.stdout.utf8))
                ) {
                    try LocalChatWire.require(
                        route["dev"] as? String == "lo" && route["gateway"] == nil
                            && !["default", "0.0.0.0/0", "::/0"].contains(
                                route["dst"] as? String ?? ""
                            ),
                        "Chat network can escape loopback"
                    )
                }
            }
            let listeners = try await inside("/usr/bin/ss", ["-Hltn"])
            try LocalChatWire.require(
                listeners.stdout.isEmpty,
                "Unexpected private listener before fixture startup"
            )
            for (role, home, uid) in [("server", "model", "45191"), ("client", "chat", "45192")] {
                for path in ["tmp", "home/" + home] {
                    try await inside(
                        "/usr/bin/mount",
                        [
                            "-t", "tmpfs", "-o",
                            "size=96M,mode=0700,uid=\(uid),gid=\(uid),nosuid,nodev,noexec", "tmpfs",
                            roles.appendingPathComponent(role + "/" + path).path,
                        ]
                    )
                }
            }
            try await inside(
                "/usr/bin/mount",
                [
                    "-t", "tmpfs", "-o",
                    "size=1M,nr_inodes=128,mode=0700,uid=45191,gid=45191,nosuid,nodev,noexec",
                    "tmpfs",
                    roles.appendingPathComponent("server/models/manifests-v2").path,
                ]
            )
            try await inside(
                "/usr/bin/install",
                [
                    "-d", "-m", "700", "-o", "45192", "-g", "45192",
                    roles.appendingPathComponent("client/tmp/coverage").path,
                ]
            )
            coverageReady = true
        }

        func role(
            _ name: String,
            label: String,
            prompt: String? = nil,
            interactive: Bool = false,
            serviceArguments: [String]? = nil,
            token: String? = nil,
            workspaceRead: Bool = false,
            timeout: Double = 200
        ) async throws -> WendyE2ELiveProcess {
            let request = directory.appendingPathComponent(label + ".role-request.json")
            var input: [String: Any] = [
                "role": name, "root": roles.appendingPathComponent(name).path,
                "unit": unit, "workspaceRead": workspaceRead, "interactive": interactive,
            ]
            if let prompt { input["prompt"] = prompt }
            if let serviceArguments { input["serviceArguments"] = serviceArguments }
            if let token { input["token"] = token }
            if name != "client" { input["workspaceRead"] = false }
            try LocalChatPreparation.write(
                try JSONSerialization.data(withJSONObject: input),
                to: request,
                mode: 0o600
            )
            let argv =
                try namespaceArguments() + [
                    "--", "/usr/bin/unshare", "--mount", "--propagation", "private", "--pid",
                    "--fork",
                    "--kill-child=KILL", runner, "--local-chat-role", request.path,
                ]
            let process = try await cli.startProcess(
                executable: "/usr/bin/nsenter",
                arguments: argv,
                environment: ["PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"],
                mode: interactive ? .pty(rows: 48, columns: 128, term: "xterm-256color") : .pipes,
                timeoutSeconds: timeout,
                terminationGraceSeconds: 12,
                transcriptLimit: 64 << 20
            )
            processes.append(process)
            return process
        }

        func childPIDs(_ pid: Int32) throws -> [Int32] {
            guard let data = try readProc("/proc/\(pid)/task/\(pid)/children") else { return [] }
            let contents = String(decoding: data, as: UTF8.self)
            let names = contents.split(whereSeparator: { $0.isWhitespace })
            let children = names.compactMap { Int32($0) }
            try LocalChatWire.require(
                children.count == names.count,
                "Invalid owned child inventory"
            )
            return children
        }

        func descendants(_ pid: Int32) throws -> [Int32] {
            var result: [Int32] = []
            for child in try childPIDs(pid) {
                result.append(child)
                result += try descendants(child)
            }
            return result
        }

        func pin(
            _ process: WendyE2ELiveProcess,
            executable: String,
            uid: UInt32
        ) async throws -> Pin {
            #if os(Linux)
                let leader = await process.pid
                let deadline = ContinuousClock.now.advanced(by: .seconds(15))
                while .now < deadline {
                    let candidates = [leader] + (try descendants(leader))
                    for pid in candidates {
                        let fd = local_chat_pidfd_open(pid)
                        if fd < 0 && errno == ESRCH { continue }
                        try LocalChatWire.require(fd >= 0, "Could not pin owned role PID")
                        var accepted = false
                        defer { if !accepted { close(fd) } }
                        var actual = stat()
                        var expected = stat()
                        guard stat("/proc/\(pid)/exe", &actual) == 0,
                            stat(executable, &expected) == 0,
                            actual.st_dev == expected.st_dev && actual.st_ino == expected.st_ino
                        else { continue }
                        let attributes = try FileManager.default.attributesOfItem(
                            atPath: "/proc/\(pid)"
                        )
                        guard (attributes[.ownerAccountID] as? NSNumber)?.uint32Value == uid else {
                            continue
                        }
                        let membership = try String(
                            contentsOfFile: "/proc/\(pid)/cgroup",
                            encoding: .utf8
                        )
                        try LocalChatWire.require(
                            membership.trimmingCharacters(in: .whitespacesAndNewlines)
                                == "0::/system.slice/" + unit,
                            "Role did not join owned limits"
                        )
                        let pin = Pin(
                            pid: pid,
                            descriptor: fd,
                            launcher: process,
                            executable: executable
                        )
                        try LocalChatWire.require(try !exited(pin), "Role exited before admission")
                        accepted = true
                        pins.append(pin)
                        try save(
                            "role-\(pid).json",
                            [
                                "pid": pid, "launcherPID": leader, "executable": executable,
                                "uid": uid,
                                "cgroup": membership.trimmingCharacters(
                                    in: .whitespacesAndNewlines
                                ),
                                "pidNamespace": FileManager.default.destinationOfSymbolicLink(
                                    atPath: "/proc/\(pid)/ns/pid"
                                ),
                            ]
                        )
                        return pin
                    }
                    try await Task.sleep(for: .milliseconds(25))
                }
                throw LocalChatWire.Failure(
                    description: "Owned launcher did not exec its expected role"
                )
            #else
                throw LocalChatWire.Failure(description: "Role PID admission requires Linux")
            #endif
        }

        func exited(_ pin: Pin) throws -> Bool {
            #if os(Linux)
                var observation = pollfd(fd: pin.descriptor, events: Int16(POLLIN), revents: 0)
                let count = poll(&observation, 1, 0)
                if count < 0 && errno == EINTR { return false }
                try LocalChatWire.require(
                    count >= 0 && observation.revents & Int16(POLLNVAL | POLLERR) == 0,
                    "Invalid role completion observation"
                )
                return observation.revents & Int16(POLLIN | POLLHUP) != 0
            #else
                throw LocalChatWire.Failure(description: "Role completion requires Linux")
            #endif
        }

        func signal(_ pin: Pin, _ number: Int32, allowExited: Bool = false) throws {
            #if os(Linux)
                if local_chat_pidfd_signal(pin.descriptor, number) != 0 {
                    try LocalChatWire.require(
                        allowExited && errno == ESRCH,
                        "Could not signal pinned role"
                    )
                }
            #else
                throw LocalChatWire.Failure(description: "Role signalling requires Linux")
            #endif
        }
    }

#endif
