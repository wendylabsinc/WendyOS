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

    #if os(Linux)
        private static func processArguments(_ pid: Int) throws -> [Data] {
            let raw = try data("/proc/\(pid)/cmdline")
            return raw.split(separator: 0, omittingEmptySubsequences: false).map(Data.init)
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

        private static func endpoint(_ cli: WendyE2ESession) async throws -> [String: Any] {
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
