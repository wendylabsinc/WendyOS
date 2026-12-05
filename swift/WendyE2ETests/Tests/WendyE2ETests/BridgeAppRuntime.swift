import Crypto
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#endif

/// Swift-owned checks that the private app runtime and optional egress peer are
/// ready before the bridge app is installed.
enum BridgeAppRuntime {
    private static let endpointDirectory = "/run/wendy-e2e-egress"
    private static let endpointAddress = "192.0.2.2"
    private static let runtimeAddress = "192.0.2.1"

    enum Failure: Error, CustomStringConvertible {
        case invalidState(String)

        var description: String {
            switch self {
            case .invalidState(let reason): reason
            }
        }
    }

    private static func require(_ condition: Bool, _ message: String) throws {
        guard condition else { throw Failure.invalidState(message) }
    }

    private static func object(_ value: Any?, _ name: String) throws -> [String: Any] {
        guard let value = value as? [String: Any] else {
            throw Failure.invalidState("malformed \(name)")
        }
        return value
    }

    private static func rows(_ value: Any?, _ name: String) throws -> [[String: Any]] {
        guard let value = value as? [[String: Any]] else {
            throw Failure.invalidState("malformed \(name)")
        }
        return value
    }

    private static func string(_ value: Any?, _ name: String) throws -> String {
        guard let value = value as? String else {
            throw Failure.invalidState("missing or malformed \(name)")
        }
        return value
    }

    private static func json(_ text: String, _ name: String) throws -> Any {
        do { return try JSONSerialization.jsonObject(with: Data(text.utf8)) } catch {
            throw Failure.invalidState("invalid \(name) JSON: \(error)")
        }
    }

    private static func text(_ path: String) throws -> String {
        do { return try String(contentsOfFile: path, encoding: .utf8) } catch {
            throw Failure.invalidState("cannot read \(path): \(error)")
        }
    }

    private static func data(_ path: String) throws -> Data {
        do { return try Data(contentsOf: URL(fileURLWithPath: path)) } catch {
            throw Failure.invalidState("cannot read \(path): \(error)")
        }
    }

    static func taskNames(_ output: String) throws -> [String] {
        let rows = output.split(whereSeparator: \.isNewline)
        guard
            rows.first?.split(whereSeparator: \.isWhitespace).map(String.init)
                == ["TASK", "PID", "STATUS"]
        else { throw Failure.invalidState("unknown private containerd task inventory") }
        return try rows.dropFirst().map { row in
            let fields = row.split(whereSeparator: \.isWhitespace)
            guard fields.count == 3, Int(fields[1]) != nil else {
                throw Failure.invalidState("malformed private containerd task row: \(row)")
            }
            return String(fields[0])
        }
    }

    static func requireRetiredProcessIdentity(
        _ saved: [Int],
        current: [Int]?,
        label: String
    ) throws {
        guard saved.count == 2, saved[0] > 1, saved[1] > 0 else {
            throw Failure.invalidState("malformed saved \(label) identity")
        }
        try require(current != saved, "surviving \(label): \(saved)")
    }

    #if os(Linux)
        private static func pathExists(_ path: String) -> Bool {
            var value = stat()
            return lstat(path, &value) == 0
        }

        private static func processIdentity(_ pid: Int) throws -> [Int]? {
            guard FileManager.default.fileExists(atPath: "/proc/\(pid)") else { return nil }
            do { return [pid, Int(try HTTPAppFixture.taskStartTicks(pid))] } catch {
                guard FileManager.default.fileExists(atPath: "/proc/\(pid)") else { return nil }
                throw error
            }
        }

        private static func requireProcessRetired(_ identity: [Int], _ label: String) throws {
            try requireRetiredProcessIdentity(identity, current: nil, label: label)
            try requireRetiredProcessIdentity(
                identity,
                current: try processIdentity(identity[0]),
                label: label
            )
        }

        private static func cniInventory(
            _ cli: WendyE2ESession
        ) async throws
            -> (tasks: [String], containers: [String])
        {
            let prefix = ["--address", "/run/containerd/containerd.sock", "--namespace", "default"]
            let taskText = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["tasks", "ls"]
            )
            let tasks = try taskNames(taskText)
            let containersText = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["containers", "ls", "-q"]
            )
            return (
                tasks,
                containersText.isEmpty
                    ? [] : containersText.split(whereSeparator: \.isNewline).map(String.init)
            )
        }

        static func verifyRemoved(_ cli: WendyE2ESession, app: String) async throws {
            guard let workingDirectory = cli.workingDirectory else {
                throw Failure.invalidState("missing bridge scenario working directory")
            }
            let appPath = URL(fileURLWithPath: workingDirectory).appendingPathComponent(app).path
            let taskName = app + "_web"
            let cni = "/run/wendy/cni"

            let inventories = try await cniInventory(cli)
            try require(!inventories.tasks.contains(taskName), "residual task: \(taskName)")
            try require(
                !inventories.containers.contains(taskName),
                "residual container: \(taskName)"
            )
            try require(
                !pathExists("/run/wendy/netns/\(taskName)"),
                "residual namespace mount: \(taskName)"
            )

            let owner = "wendy-\(app)/\(taskName)/eth0"
            let ownerDigest = SHA256.hash(data: Data(owner.utf8)).map { String(format: "%02x", $0) }
                .joined()
            let chainInput = Data(("wendy-\(app)\(taskName)").utf8)
            let chainDigest = SHA512.hash(data: chainInput).map {
                String(format: "%02x", $0)
            }.joined()
            let nat = try await ManagedNetworkObservation.command(
                cli,
                "iptables",
                ["-t", "nat", "-S"]
            )
            let filter = try await ManagedNetworkObservation.command(
                cli,
                "iptables",
                ["-t", "filter", "-S"]
            )
            try require(
                !nat.contains("CNI-" + String(chainDigest.prefix(24))) && !nat.contains(taskName),
                "residual NAT rules: \(taskName)"
            )
            try require(!filter.contains(ownerDigest), "residual filter rules: \(taskName)")
            try require(
                !pathExists("\(cni)/bridge-internet/\(ownerDigest).json"),
                "residual bridge grant: \(taskName)"
            )

            let networkPath = appPath + "/network.json"
            var savedRows: [String: Any] = [:]
            if FileManager.default.fileExists(atPath: networkPath) {
                let root = try object(
                    JSONSerialization.jsonObject(with: data(networkPath)),
                    "network receipt"
                )
                savedRows = root
            }
            let links = try rows(
                json(
                    await ManagedNetworkObservation.command(cli, "ip", ["-j", "link"]),
                    "runtime links"
                ),
                "runtime links"
            )
            let namespacesText = try await ManagedNetworkObservation.command(
                cli,
                "lsns",
                ["-rn", "-t", "net", "-o", "NS"]
            )
            let namespaces = try Set(
                namespacesText.split(whereSeparator: \.isNewline).map { row in
                    guard let inode = Int(row) else {
                        throw Failure.invalidState(
                            "malformed network namespace inventory row: \(row)"
                        )
                    }
                    return inode
                }
            )
            let selfNamespace = try ManagedNetworkObservation.namespaceInode(Int(getpid()), "net")
            try require(namespaces.contains(selfNamespace), "incomplete namespace inventory")

            if let row = savedRows["web"] {
                let web = try object(row, "saved web network row")
                guard let netns = web["netns"] as? Int,
                    let process = web["process"] as? [Int], process.count == 2,
                    let ip = web["ip"] as? String,
                    let ifindex = web["ifindex"] as? Int
                else { throw Failure.invalidState("malformed saved web network row") }
                try require(!namespaces.contains(netns), "residual app namespace: \(taskName)")

                let rules = try rows(
                    json(
                        await ManagedNetworkObservation.command(
                            cli,
                            "ip",
                            ["-j", "-4", "rule", "show"]
                        ),
                        "IPv4 policy rules"
                    ),
                    "IPv4 policy rules"
                )
                try require(
                    !rules.contains {
                        $0["priority"] as? Int == 18_863
                            && [ip, ip + "/32"].contains($0["dst"] as? String ?? "")
                    },
                    "residual app reply rule"
                )
                try require(
                    !links.contains { $0["ifindex"] as? Int == ifindex },
                    "residual veth: \(taskName)"
                )
                try requireProcessRetired(process, "app task")
            }

            let leases = "\(cni)/\(app)/wendy-\(app)"
            if pathExists(leases) {
                let entries = try FileManager.default.contentsOfDirectory(atPath: leases)
                try require(
                    entries.allSatisfy { $0 == "lock" || $0.hasPrefix("last_reserved_ip.") },
                    "unreleased IPAM lease in \(leases)"
                )
            }
            let bridge = ManagedNetworkObservation.bridgeName(for: app)
            try require(
                !links.contains { $0["master"] as? String == bridge },
                "bridge still has an attached interface"
            )

            let avahiKey = String(
                SHA256.hash(data: Data((taskName).utf8)).map { String(format: "%02x", $0) }.joined()
                    .prefix(40)
            )
            try require(!pathExists("/run/wendy/avahi/\(avahiKey)"), "residual private Avahi stack")
            let helperPath = appPath + "/avahi-processes.json"
            if FileManager.default.fileExists(atPath: helperPath) {
                let helpers = try object(
                    JSONSerialization.jsonObject(with: data(helperPath)),
                    "Avahi process receipt"
                )
                for (kind, value) in helpers {
                    guard let identity = value as? [Int] else {
                        throw Failure.invalidState("malformed saved \(kind) identity")
                    }
                    try requireProcessRetired(identity, "private \(kind)")
                }
            }

            let empty = try await cniInventory(cli)
            try require(
                empty.tasks.isEmpty && empty.containers.isEmpty,
                "residual tasks or containers"
            )
            let files = try FileManager.default.contentsOfDirectory(atPath: workingDirectory)
            for file in files where file.hasSuffix(".task.json") {
                let receipt = try object(
                    JSONSerialization.jsonObject(with: data(workingDirectory + "/" + file)),
                    "task receipt \(file)"
                )
                for key in ["process", "shim"] {
                    guard let identity = receipt[key] as? [Int] else {
                        throw Failure.invalidState("malformed \(key) receipt in \(file)")
                    }
                    let deadline = ContinuousClock.now.advanced(by: .seconds(2))
                    while ContinuousClock.now < deadline {
                        if try processIdentity(identity[0]) != identity { break }
                        try await Task.sleep(for: .milliseconds(100))
                    }
                    try requireProcessRetired(identity, "\(key) in \(file)")
                }
            }
            for port in [18_080, 8_080] {
                let listeners = try await ManagedNetworkObservation.command(
                    cli,
                    "ss",
                    ["-H", "-lnt", "sport", "=", ":\(port)"]
                )
                try require(listeners.isEmpty, "residual listener on \(port)")
            }
        }
    #else
        static func verifyRemoved(_ cli: WendyE2ESession, app: String) async throws {
            throw Failure.invalidState("bridge runtime cleanup verification requires Linux")
        }
    #endif

    private static func normalized(_ value: Any) throws -> Data {
        try JSONSerialization.data(
            withJSONObject: value,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
    }

    private static func equalJSON(_ first: Any, _ second: Any) throws -> Bool {
        try normalized(first) == normalized(second)
    }

    static func uuid5(namespace: UUID, name: String) -> UUID {
        var bytes = withUnsafeBytes(of: namespace.uuid) { Array($0) }
        bytes.append(contentsOf: name.utf8)
        var digest = Array(Insecure.SHA1.hash(data: Data(bytes)).prefix(16))
        digest[6] = (digest[6] & 0x0f) | 0x50
        digest[8] = (digest[8] & 0x3f) | 0x80
        return UUID(
            uuid: (
                digest[0], digest[1], digest[2], digest[3], digest[4], digest[5], digest[6],
                digest[7],
                digest[8], digest[9], digest[10], digest[11], digest[12], digest[13], digest[14],
                digest[15]
            )
        )
    }

    static func verifyJournal(
        _ contents: String,
        challenges: [String],
        source: String,
        expectedDigest: String
    ) throws {
        var matching: [[String: Any]] = []
        for line in contents.split(whereSeparator: \.isNewline) {
            let value: Any
            do {
                value = try JSONSerialization.jsonObject(with: Data(line.utf8))
            } catch {
                throw Failure.invalidState("invalid request journal JSON: \(error)")
            }
            guard let row = value as? [String: Any] else {
                throw Failure.invalidState("malformed request journal row")
            }
            guard let nonce = row["nonce"] as? String else {
                throw Failure.invalidState("request journal row has no nonce")
            }
            if challenges.contains(nonce) {
                matching.append(row)
            }
        }
        let expected = challenges.map { nonce in
            ["nonce": nonce, "peer": source, "bytes": 65_537, "sha256": expectedDigest]
                as [String: Any]
        }
        try require(
            try equalJSON(matching, expected),
            "unexpected ordered server receipts: \(matching)"
        )
    }

    #if os(Linux)
        private static func processArguments(_ pid: Int) throws -> [Data] {
            let raw = try data("/proc/\(pid)/cmdline")
            var arguments: [Data] = []
            var start = raw.startIndex
            for end in raw.indices where raw[end] == 0 {
                arguments.append(Data(raw[start..<end]))
                start = raw.index(after: end)
            }
            if start < raw.endIndex {
                arguments.append(Data(raw[start..<raw.endIndex]))
            } else if raw.last == 0 {
                arguments.append(Data())
            }
            return arguments
        }

        private static func sameFile(_ first: String, _ second: String) throws -> Bool {
            var left = stat()
            guard stat(first, &left) == 0 else {
                throw Failure.invalidState("cannot stat \(first): \(errno)")
            }
            var right = stat()
            guard stat(second, &right) == 0 else {
                throw Failure.invalidState("cannot stat \(second): \(errno)")
            }
            return left.st_dev == right.st_dev && left.st_ino == right.st_ino
        }

        private static func inode(_ path: String) throws -> Int {
            var value = stat()
            guard stat(path, &value) == 0 else {
                throw Failure.invalidState("cannot stat \(path): \(errno)")
            }
            return Int(value.st_ino)
        }

        private static func agentIdentity(run: String, binaries: String) throws -> [Int] {
            let pidPath = URL(fileURLWithPath: run).appendingPathComponent("managed-agent/pid").path
            guard let pid = Int(try text(pidPath).trimmingCharacters(in: .whitespacesAndNewlines)),
                pid > 1
            else { throw Failure.invalidState("invalid managed Agent PID") }

            let executable = "/proc/\(pid)/exe"
            let expected = URL(fileURLWithPath: binaries).appendingPathComponent("wendy-agent").path
            try require(try sameFile(executable, expected), "unexpected Agent executable")

            let environment = try data("/proc/\(pid)/environ")
                .split(separator: 0)
                .map { String(decoding: $0, as: UTF8.self) }
            let managed = URL(fileURLWithPath: run).appendingPathComponent("managed-agent").path
            try require(
                environment.contains("WENDY_CONFIG_PATH=\(managed)/config"),
                "Agent does not own this run's config"
            )
            try require(environment.contains("WENDY_AGENT_PORT=50051"), "wrong managed port")

            func parent(_ process: Int) throws -> Int {
                let contents = try text("/proc/\(process)/stat")
                guard let close = contents.lastIndex(of: ")") else {
                    throw Failure.invalidState("malformed process stat for \(process)")
                }
                let fields = contents[contents.index(after: close)...].split(
                    whereSeparator: \.isWhitespace
                )
                guard fields.count > 1, let parent = Int(fields[1]) else {
                    throw Failure.invalidState("missing process parent for \(process)")
                }
                return parent
            }

            let launcher = try parent(pid)
            let current = Int(getpid())
            var ancestor = current
            while ancestor > 1 && ancestor != launcher { ancestor = try parent(ancestor) }
            try require(
                ancestor == launcher && launcher > 1,
                "Agent and scenario do not share a launcher"
            )
            let launcherArguments = try processArguments(launcher)
            try require(
                launcherArguments.contains {
                    URL(fileURLWithPath: String(decoding: $0, as: UTF8.self)).lastPathComponent
                        == "E2ETest.sh"
                },
                "unexpected launcher"
            )

            var listeners: Set<String> = []
            for name in ["tcp", "tcp6"] {
                let path = "/proc/net/\(name)"
                guard FileManager.default.fileExists(atPath: path) else { continue }
                for line in try text(path).split(whereSeparator: \.isNewline).dropFirst() {
                    let fields = line.split(whereSeparator: \.isWhitespace)
                    let port =
                        fields.count > 9
                        ? fields[1].split(separator: ":").last.flatMap { Int($0, radix: 16) }
                        : nil
                    if port == 50051, fields[3] == "0A" {
                        listeners.insert("socket:[\(fields[9])]")
                    }
                }
            }
            var ownedListeners: Set<String> = []
            for descriptor in try FileManager.default.contentsOfDirectory(atPath: "/proc/\(pid)/fd")
            {
                let path = "/proc/\(pid)/fd/\(descriptor)"
                if let target = try? FileManager.default.destinationOfSymbolicLink(atPath: path),
                    listeners.contains(target)
                {
                    ownedListeners.insert(target)
                }
            }
            try require(
                !listeners.isEmpty && listeners.isSubset(of: ownedListeners),
                "loopback listener ownership mismatch"
            )
            try require(
                try ManagedNetworkObservation.namespaceInode(pid, "mnt")
                    == ManagedNetworkObservation.namespaceInode(Int(getpid()), "mnt"),
                "unexpected Agent mount namespace"
            )
            return [pid, Int(try HTTPAppFixture.taskStartTicks(pid))]
        }

        private static func requireNoDefaultRoute(
            _ cli: WendyE2ESession,
            prefix: [String] = []
        ) async throws {
            for family in ["-4", "-6"] {
                let output = try await ManagedNetworkObservation.command(
                    cli,
                    prefix.isEmpty ? "ip" : "nsenter",
                    prefix.isEmpty
                        ? ["-j", family, "route", "show", "table", "all"]
                        : prefix + ["ip", "-j", family, "route", "show", "table", "all"]
                )
                let routes = try rows(json(output, "\(family) route"), "\(family) route")
                try require(
                    !routes.contains {
                        let destination = $0["dst"] as? String
                        return ["default", "0.0.0.0/0", "::/0"].contains(destination ?? "")
                            && ($0["type"] as? String ?? "unicast") == "unicast"
                    },
                    "unexpected \(family) default route"
                )
            }
        }

        static func endpoint(_ cli: WendyE2ESession) async throws -> [String: Any] {
            guard
                let pid = Int(
                    try text(endpointDirectory + "/pid").trimmingCharacters(
                        in: .whitespacesAndNewlines
                    )
                ), pid > 1
            else { throw Failure.invalidState("invalid egress endpoint PID") }

            let server = HTTPAppFixture.supportDirectory.appendingPathComponent("bridge_http.py")
                .path
            let expected: [Data] = [
                Data(server.utf8), Data("serve".utf8), Data(endpointDirectory.utf8),
                Data(endpointAddress.utf8), Data(),
            ]
            let arguments = try processArguments(pid)
            try require(
                arguments.count >= expected.count
                    && Array(arguments.suffix(expected.count)) == expected,
                "unexpected endpoint process"
            )
            let ownPID = Int(getpid())
            for kind in ["mnt", "pid"] {
                try require(
                    try ManagedNetworkObservation.namespaceInode(pid, kind)
                        == ManagedNetworkObservation.namespaceInode(ownPID, kind),
                    "endpoint has unexpected \(kind) namespace"
                )
            }
            let endpointNamespace = try ManagedNetworkObservation.namespaceInode(pid, "net")
            try require(
                endpointNamespace != ManagedNetworkObservation.namespaceInode(ownPID, "net")
                    && endpointNamespace != inode("/proc/1/root/proc/1/ns/net"),
                "endpoint must run in its own network namespace inside the owned runtime"
            )

            let remote = ["-t", String(pid), "-n"]
            let links = try await linkRows(cli, prefix: [])
            try require(
                try interfaceNames(links, "runtime") == Set(["lo", "e2e-out"]),
                "unowned runtime interfaces"
            )
            let peerLinks = try await linkRows(cli, prefix: remote)
            try require(
                try interfaceNames(peerLinks, "endpoint") == Set(["lo", "e2e-in"]),
                "unexpected endpoint interfaces"
            )

            let out = try await link(cli, name: "e2e-out", prefix: [])
            let inside = try await link(cli, name: "e2e-in", prefix: remote)
            try require(
                out["link_index"] as? Int == inside["ifindex"] as? Int
                    && inside["link_index"] as? Int == out["ifindex"] as? Int,
                "veth peer mismatch"
            )
            try await requireNoDefaultRoute(cli)
            try await requireNoDefaultRoute(cli, prefix: remote)
            let payload = try data(endpointDirectory + "/payload.bin")
            let digest = SHA256.hash(data: payload).map { String(format: "%02x", $0) }.joined()
            return [
                "process": [pid, Int(try HTTPAppFixture.taskStartTicks(pid))],
                "netns": endpointNamespace,
                "payload": digest,
            ]
        }

        private static func executableName(_ pid: Int) throws -> String {
            let path = try FileManager.default.destinationOfSymbolicLink(atPath: "/proc/\(pid)/exe")
            return URL(fileURLWithPath: path).lastPathComponent
        }

        private static func busOwner(_ path: String, executable: String) throws -> [Int] {
            let fd = socket(AF_UNIX, Int32(SOCK_STREAM.rawValue | SOCK_CLOEXEC.rawValue), 0)
            guard fd >= 0 else { throw Failure.invalidState("cannot open Unix socket: \(errno)") }
            defer { _ = close(fd) }
            var timeout = timeval(tv_sec: 2, tv_usec: 0)
            guard
                setsockopt(
                    fd,
                    SOL_SOCKET,
                    SO_RCVTIMEO,
                    &timeout,
                    socklen_t(MemoryLayout<timeval>.size)
                ) == 0,
                setsockopt(
                    fd,
                    SOL_SOCKET,
                    SO_SNDTIMEO,
                    &timeout,
                    socklen_t(MemoryLayout<timeval>.size)
                ) == 0
            else { throw Failure.invalidState("cannot bound Unix socket connection: \(errno)") }
            var address = sockaddr_un()
            address.sun_family = sa_family_t(AF_UNIX)
            let bytes = Array(path.utf8)
            guard !bytes.isEmpty, !bytes.contains(0),
                bytes.count < MemoryLayout.size(ofValue: address.sun_path)
            else {
                throw Failure.invalidState("invalid Unix socket path")
            }
            withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
            let result = withUnsafePointer(to: &address) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            guard result == 0 else {
                throw Failure.invalidState("cannot connect Unix socket: \(errno)")
            }
            var credentials = [Int32](repeating: 0, count: 3)
            let expectedLength = socklen_t(credentials.count * MemoryLayout<Int32>.size)
            var length = expectedLength
            let status = credentials.withUnsafeMutableBytes {
                getsockopt(fd, SOL_SOCKET, SO_PEERCRED, $0.baseAddress, &length)
            }
            let pid = Int(credentials[0])
            try require(
                status == 0 && length == expectedLength && pid > 1,
                "missing Unix socket peer PID"
            )
            try require(try executableName(pid) == executable, "foreign \(executable) socket")
            return [pid, Int(try HTTPAppFixture.taskStartTicks(pid))]
        }

        static func verifyReceipt(
            _ cli: WendyE2ESession,
            app: String,
            nonce: String,
            location: String
        ) async throws {
            guard let workingDirectory = cli.workingDirectory else {
                throw Failure.invalidState("missing bridge scenario working directory")
            }
            let appPath = URL(fileURLWithPath: workingDirectory).appendingPathComponent(app).path
            let network = try object(
                JSONSerialization.jsonObject(with: data(appPath + "/network.json")),
                "network receipt"
            )
            let row = try object(network["web"], "web network row")
            guard let savedProcess = row["process"] as? [Int] else {
                throw Failure.invalidState("malformed saved web process")
            }
            let pids = try await ManagedNetworkObservation.servicePIDs(
                cli,
                app: app,
                services: ["web"]
            )
            guard let pid = pids["web"] else { throw Failure.invalidState("missing web task") }
            let service = try await ManagedNetworkObservation.serviceNetwork(
                cli,
                app: app,
                service: "web",
                pid: pid,
                bridgeInternet: true
            )
            try require(service.process == savedProcess, "replaced app")

            let source: String
            let digest: String
            let directory: String
            if location == "peer" {
                let saved = try object(
                    JSONSerialization.jsonObject(
                        with: data(
                            URL(fileURLWithPath: workingDirectory)
                                .appendingPathComponent("egress-endpoint.json").path
                        )
                    ),
                    "saved endpoint"
                )
                let current = try await endpoint(cli)
                try require(try equalJSON(current, saved), "endpoint identity or file changed")
                source = runtimeAddress
                digest = try string(saved["payload"], "saved endpoint digest")
                directory = endpointDirectory
            } else {
                try require(location == "app", "unknown receipt location")
                source = try string(row["ip"], "app source address")
                digest = try string(row["fileSHA256"], "app payload digest")
                directory = "/proc/\(pid)/root/tmp/bridge-file"
                let key = String(
                    SHA256.hash(data: Data((app + "_web").utf8)).map { String(format: "%02x", $0) }
                        .joined().prefix(40)
                )
                let state = "/run/wendy/avahi/\(key)"
                guard
                    let daemon = Int(
                        try text(state + "/daemon-run/pid").trimmingCharacters(
                            in: .whitespacesAndNewlines
                        )
                    )
                else {
                    throw Failure.invalidState("invalid Avahi daemon PID")
                }
                try require(try executableName(daemon) == "avahi-daemon", "unexpected Avahi daemon")
                try require(
                    try ManagedNetworkObservation.namespaceInode(daemon, "net") == row["netns"]
                        as? Int,
                    "private Avahi daemon outside app network"
                )
                let helpers = [
                    "avahi": [daemon, Int(try HTTPAppFixture.taskStartTicks(daemon))],
                    "bus": try busOwner(state + "/bus.sock", executable: "dbus-daemon"),
                    "proxy": try busOwner(
                        state + "/proxy/system_bus_socket",
                        executable: "xdg-dbus-proxy"
                    ),
                ]
                let helperData = try JSONSerialization.data(
                    withJSONObject: helpers,
                    options: [.sortedKeys]
                )
                try helperData.write(
                    to: URL(fileURLWithPath: appPath + "/avahi-processes.json"),
                    options: .atomic
                )
            }

            let journal = try text(directory + "/requests.jsonl")
            var challenges = [nonce]
            if location == "app" {
                guard let namespace = UUID(uuidString: nonce) else {
                    throw Failure.invalidState("invalid challenge UUID")
                }
                challenges.append(
                    uuid5(namespace: namespace, name: "after withdrawal").uuidString.lowercased()
                )
            }
            try verifyJournal(
                journal,
                challenges: challenges,
                source: source,
                expectedDigest: digest
            )
        }

        private static func linkRows(
            _ cli: WendyE2ESession,
            prefix: [String]
        ) async throws -> [[String: Any]] {
            let output: String
            if prefix.isEmpty {
                output = try await ManagedNetworkObservation.command(cli, "ip", ["-j", "link"])
            } else {
                output = try await ManagedNetworkObservation.command(
                    cli,
                    "nsenter",
                    prefix + ["ip", "-j", "link"]
                )
            }
            return try rows(json(output, "link"), "link")
        }

        private static func interfaceNames(
            _ rows: [[String: Any]],
            _ name: String
        ) throws -> Set<String> {
            try Set(
                rows.map { row in
                    guard let interface = row["ifname"] as? String, !interface.isEmpty else {
                        throw Failure.invalidState("malformed \(name) interface")
                    }
                    return interface
                }
            )
        }

        private static func link(
            _ cli: WendyE2ESession,
            name: String,
            prefix: [String]
        ) async throws -> [String: Any] {
            let args = prefix + ["ip", "-j", "-d", "link", "show", "dev", name]
            let rows = try rows(
                json(
                    await ManagedNetworkObservation.command(
                        cli,
                        prefix.isEmpty ? "ip" : "nsenter",
                        prefix.isEmpty ? Array(args.dropFirst()) : args
                    ),
                    "link \(name)"
                ),
                "link \(name)"
            )
            guard rows.count == 1, let row = rows.first else {
                throw Failure.invalidState("missing link \(name)")
            }
            try require((row["flags"] as? [String])?.contains("UP") == true, "link \(name) is down")
            let linkInfo = try object(row["linkinfo"], "link kind")
            try require(linkInfo["info_kind"] as? String == "veth", "wrong endpoint link: \(name)")
            return row
        }

        private static func address(
            _ cli: WendyE2ESession,
            name: String,
            prefix: [String],
            expected: String
        ) async throws {
            let args = prefix + ["ip", "-j", "-4", "address", "show", "dev", name]
            let output = try await ManagedNetworkObservation.command(
                cli,
                prefix.isEmpty ? "ip" : "nsenter",
                prefix.isEmpty ? Array(args.dropFirst()) : args
            )
            let interfaces = try rows(json(output, "\(name) address"), "\(name) address")
            guard interfaces.count == 1 else {
                throw Failure.invalidState("unexpected \(name) address count")
            }
            let addresses = try rows(interfaces[0]["addr_info"], "\(name) addresses")
            let actual = try addresses.map { row -> String in
                guard let local = row["local"] as? String,
                    let bits = row["prefixlen"] as? Int
                else {
                    throw Failure.invalidState("malformed address row for \(name)")
                }
                return "\(local)/\(bits)"
            }
            try require(
                actual == [expected + "/30"],
                "endpoint addressing mismatch for \(name)"
            )
        }
    #else
        static func verifyReceipt(
            _ cli: WendyE2ESession,
            app: String,
            nonce: String,
            location: String
        ) async throws {
            throw Failure.invalidState("bridge receipt verification requires Linux")
        }
    #endif

    static func verifyBefore(
        _ cli: WendyE2ESession,
        run: String,
        binaries: String,
        image: String,
        mode: BridgeAppFixture.Mode
    ) async throws -> String? {
        #if os(Linux)
            // The runner's network-preflight runs before its egress veth is
            // provisioned. Recheck private containerd after Agent startup here.
            try await HTTPAppFixture.verifyManagedAgent(cli, ["runtime"])
            let agent = try agentIdentity(run: run, binaries: binaries)
            for kind in ["mnt", "pid", "net"] {
                try require(
                    try ManagedNetworkObservation.namespaceInode(agent[0], kind)
                        == ManagedNetworkObservation.namespaceInode(Int(getpid()), kind),
                    "managed Agent is outside the runtime \(kind) namespace"
                )
            }
            let ctr = ["--address", "/run/containerd/containerd.sock", "--namespace", "default"]
            let taskOutput = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                ctr + ["tasks", "ls"]
            )
            let taskRows = taskOutput.split(whereSeparator: \.isNewline)
            let taskHeader = taskRows.first?.split(whereSeparator: \.isWhitespace).map(String.init)
            try require(
                taskHeader == ["TASK", "PID", "STATUS"] && taskRows.count == 1,
                "private containerd must have an empty task inventory"
            )
            let containers = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                ctr + ["containers", "ls", "-q"]
            )
            try require(
                containers.isEmpty,
                "private containerd must have an empty container inventory"
            )
            let images = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                ctr + ["images", "ls"]
            )
            let imageRows = images.split(whereSeparator: \.isNewline).dropFirst()
            let expectedDigest = String(image.split(separator: "@", maxSplits: 1).last ?? "")
            try require(
                imageRows.contains { row in
                    let columns = row.split(whereSeparator: \.isWhitespace)
                    return columns.count > 2 && String(columns[0]) == image
                        && String(columns[2]) == expectedDigest
                },
                "pinned image not imported"
            )
            let interfaceRows = try rows(
                json(
                    await ManagedNetworkObservation.command(cli, "ip", ["-j", "link"]),
                    "runtime links"
                ),
                "runtime links"
            )
            let names = try interfaceNames(interfaceRows, "runtime")
            try require(
                interfaceRows.contains {
                    $0["ifname"] as? String == "lo"
                        && ($0["flags"] as? [String])?.contains("UP") == true
                },
                "runtime loopback is down"
            )
            try await requireNoDefaultRoute(cli)

            var payloadDigest: String?
            if mode == .egress {
                try require(names == ["lo", "e2e-out"], "unowned runtime interfaces")
                let endpoint = try await self.endpoint(cli)
                payloadDigest = endpoint["payload"] as? String
                let data = try JSONSerialization.data(
                    withJSONObject: endpoint,
                    options: [.sortedKeys, .withoutEscapingSlashes]
                )
                guard let workingDirectory = cli.workingDirectory else {
                    throw Failure.invalidState("missing bridge scenario working directory")
                }
                try data.write(
                    to: URL(fileURLWithPath: workingDirectory)
                        .appendingPathComponent("egress-endpoint.json"),
                    options: .withoutOverwriting
                )
                try await address(cli, name: "e2e-out", prefix: [], expected: runtimeAddress)
                guard let endpointPID = (endpoint["process"] as? [Int])?.first else {
                    throw Failure.invalidState("missing egress endpoint PID")
                }
                try await address(
                    cli,
                    name: "e2e-in",
                    prefix: ["-t", String(endpointPID), "-n"],
                    expected: endpointAddress
                )
            } else {
                try require(
                    mode == .avahi && names == ["lo"],
                    "Avahi requires fresh loopback-only runtime"
                )
            }
            let listener = try await ManagedNetworkObservation.command(
                cli,
                "ss",
                ["-H", "-lnt", "sport", "=", ":8080"]
            )
            try require(listener.isEmpty, "pre-existing runtime listener")
            return payloadDigest
        #else
            throw Failure.invalidState("bridge runtime observation requires Linux")
        #endif
    }
}
