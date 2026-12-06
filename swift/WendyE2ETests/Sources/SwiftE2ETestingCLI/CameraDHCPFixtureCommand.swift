import ArgumentParser
import Foundation

#if os(Linux)
    import CoreFoundation
    import Glibc
    import Subprocess
    import SystemPackage
#endif

struct CameraDHCPFixtureCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "camera-dhcp-fixture",
        abstract: "Observe the isolated camera DHCP test namespaces."
    )
    enum Operation: String, ExpressibleByArgument {
        case topology
        case agent, addresses, serving, withdrawn
    }
    @Argument var operation: Operation

    static func runCallback(arguments: [String]) async throws {
        let event = try CameraDHCPCallback.event(arguments: arguments)
        #if os(Linux)
            try await CameraDHCPHost().bind(event: event)
        #else
            throw ValidationError("The camera DHCP callback requires Linux")
        #endif
    }

    func run() async throws {
        #if os(Linux)
            let host = CameraDHCPHost()
            switch operation {
            case .agent:
                _ = try await host.inventory()
                let agent = try host.agentIdentity()
                FileHandle.standardOutput.write(
                    try JSONSerialization.data(withJSONObject: [
                        "pid": agent.pid, "config": agent.config.path,
                    ])
                )
            case .addresses, .serving:
                let addresses = try await host.addresses()
                if operation == .serving {
                    let agent = try host.agentIdentity()
                    guard try agent.ownsAll(host.serverSockets()) else {
                        throw ValidationError("Camera DHCP server socket ownership mismatch")
                    }
                }
                FileHandle.standardOutput.write(
                    try JSONSerialization.data(withJSONObject: addresses)
                )
            case .withdrawn:
                let until = ContinuousClock.now + .seconds(5)
                while true {
                    let addresses = try await host.addresses()
                    if addresses.isEmpty, try host.serverSockets().isEmpty,
                        try await host.rows("camagent", ["-4", "route", "show", "dev", "camera0"])
                            .isEmpty
                    {
                        break
                    }
                    guard ContinuousClock.now < until else {
                        throw ValidationError(
                            "Camera address, route or server socket survived withdrawal"
                        )
                    }
                    try await Task.sleep(for: .milliseconds(100))
                }
            case .topology:
                let inventory = try await host.inventory()
                FileHandle.standardOutput.write(
                    try JSONSerialization.data(withJSONObject: inventory)
                )
            }
        #else
            throw ValidationError("The camera DHCP host fixture requires Linux")
        #endif
    }
}

#if os(Linux)
    private struct CameraDHCPHost {
        typealias Row = [String: Any]
        let root = URL(fileURLWithPath: "/run/wendy-e2e-camera-dhcp")
        let fs = FileManager.default
        let env = ProcessInfo.processInfo.environment

        func text(_ path: String) throws -> String {
            let input = try FileHandle(forReadingFrom: URL(fileURLWithPath: path))
            defer { try? input.close() }
            guard let string = String(data: try input.readToEnd() ?? Data(), encoding: .utf8) else {
                throw ValidationError("Invalid UTF-8 at " + path)
            }
            return string.trimmingCharacters(in: .whitespacesAndNewlines)
        }

        func managedAgent() throws -> Int32 {
            guard let run = env["WENDY_E2E_RUN_DIR"], let bins = env["WENDY_E2E_AGENT_BIN_DIR"],
                let pid = Int32(try text(run + "/managed-agent/pid")), pid > 1
            else { throw ValidationError("Missing managed camera Agent") }
            let proc = "/proc/\(pid)"
            guard try ManagedAgentRuntime.sameFile(proc + "/exe", bins + "/wendy-agent"),
                try ManagedAgentRuntime.sameFile(proc + "/ns/net", "/proc/self/ns/net"),
                try text(proc + "/cgroup") == text("/proc/self/cgroup")
            else { throw ValidationError("Foreign camera Agent") }
            return pid
        }

        // Each read/mutation has its own wall-clock bound, including the callback launched by udhcpc.
        func ip(_ args: [String]) async throws -> Data {
            let result = try await Subprocess.run(
                .path("/usr/bin/timeout"),
                arguments: Arguments(["-k", "1", "4", "ip"] + args),
                output: BytesOutput.bytes(limit: 2 * 1024 * 1024),
                error: BytesOutput.bytes(limit: 64 * 1024)
            )
            guard result.terminationStatus.isSuccess else {
                throw ValidationError(
                    "ip \(args) failed: " + String(decoding: result.standardError, as: UTF8.self)
                )
            }
            return Data(result.standardOutput)
        }

        func rows(_ namespace: String, _ args: [String]) async throws -> [Row] {
            let data = try await ip(["-n", namespace, "-j"] + args)
            guard let entries = try JSONSerialization.jsonObject(with: data) as? [Row] else {
                throw ValidationError("Invalid ip inventory in " + namespace)
            }
            return entries
        }

        struct Owner: Decodable {
            let initial, suite, net: [String: String]
            let boot, cgroup: String
        }

        func owner() throws -> Owner {
            let file = root.appendingPathComponent("owner.json")
            let files: [(URL, mode_t, mode_t)] = [
                (root, 0o700, Glibc.S_IFDIR), (file, 0o600, Glibc.S_IFREG),
            ]
            for (url, mode, kind) in files {
                var info = stat()
                guard geteuid() == 0, url.resolvingSymlinksInPath().path == url.path,
                    lstat(url.path, &info) == 0,
                    info.st_uid == 0, info.st_mode & 0o7777 == mode,
                    info.st_mode & Glibc.S_IFMT == kind
                else {
                    throw ValidationError("Invalid camera fixture ownership or mode at " + url.path)
                }
            }
            let o = try JSONDecoder().decode(Owner.self, from: Data(contentsOf: file))
            guard try o.boot == text("/proc/sys/kernel/random/boot_id") else {
                throw ValidationError("Stale camera fixture boot")
            }
            return o
        }

        func requireNamespaces(_ o: Owner) throws {
            for kind in ["net", "pid", "mnt"] {
                let current = try fs.destinationOfSymbolicLink(atPath: "/proc/self/ns/" + kind)
                guard let original = o.initial[kind],
                    original.range(
                        of: "^" + kind + #":\[[1-9][0-9]*\]$"#,
                        options: .regularExpression
                    ) != nil,
                    current != original, current == o.suite[kind]
                else { throw ValidationError("Unexpected " + kind + " namespace") }
            }
            guard try text("/proc/self/cgroup") == o.cgroup,
                o.cgroup.range(
                    of: #"^0::/wendy-camera-dhcp-(lease|competition|cidr)-[0-9]+$"#,
                    options: .regularExpression
                ) != nil,
                Set(o.net.keys) == ["camagent", "camclient", "camother", "camswitch"],
                Set(o.net.values).count == 4,
                let originalNet = o.initial["net"], !o.net.values.contains(originalNet),
                o.net["camagent"] == o.suite["net"]
            else {
                throw ValidationError("Outside owned camera namespaces or cgroup")
            }
            for (ns, identity) in o.net {
                var info = stat()
                guard lstat("/run/netns/" + ns, &info) == 0,
                    info.st_mode & Glibc.S_IFMT != Glibc.S_IFLNK,
                    identity == "net:[\(info.st_ino)]"
                else { throw ValidationError("Replaced namespace: " + ns) }
            }
        }

        func inventory() async throws -> [String: [String: Row]] {
            let o = try owner()
            try requireNamespaces(o)
            var inventory = [String: [String: Row]]()
            for ns in o.net.keys {
                var links = [String: Row]()
                for row in try await rows(ns, ["-d", "link", "show"]) {
                    guard let name = row["ifname"] as? String,
                        links.updateValue(row, forKey: name) == nil
                    else {
                        throw ValidationError("Invalid interface inventory in " + ns)
                    }
                }
                inventory[ns] = links
            }
            guard let lo = inventory["camagent"]?["lo"], lo["ifindex"] as? Int == 1,
                lo["link_type"] as? String == "loopback",
                (lo["flags"] as? [String])?.contains("LOOPBACK") == true
            else { throw ValidationError("Unexpected Agent loopback") }
            // Persist each raw inventory before classifying its routes, including failures.
            let log = root.appendingPathComponent("routing-" + UUID().uuidString + ".log")
            var dumps: [(String, String, [Row], [String])] = []
            let fd = open(log.path, O_WRONLY | O_CLOEXEC | O_CREAT | O_EXCL, 0o600)
            guard fd >= 0 else { throw ValidationError("Cannot create camera routing observation") }
            let captured = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? captured.close() }
            for (ns, id) in o.net.sorted(by: { $0.key < $1.key }) {
                for family in ["-4", "-6"] {
                    let routes = try await rows(ns, [family, "route", "show", "table", "all"])
                    let rules = String(
                        decoding: try await ip(["-n", ns, family, "rule", "show"]),
                        as: UTF8.self
                    )
                    .split(separator: "\n").map {
                        $0.split(whereSeparator: \.isWhitespace).joined(separator: " ")
                    }
                    try captured.write(
                        contentsOf: JSONSerialization.data(withJSONObject: [
                            "namespace": ns, "identity": id, "family": family, "routes": routes,
                            "rules": rules,
                        ])
                    )
                    try captured.write(contentsOf: Data([10]))
                    dumps.append((ns, family, routes, rules))
                }
            }
            for (ns, family, routes, rules) in dumps {
                try CameraDHCPRouting.check(
                    namespace: ns,
                    family: family,
                    routes: routes,
                    rules: rules
                ) { _ = try managedAgent() }
            }
            var ids = [String: [String: Int]]()
            for ns in o.net.keys {
                var mapped = [String: Int]()
                for row in try await rows(ns, ["netns", "list"]) {
                    if let name = row["name"] as? String, let id = row["id"] as? Int {
                        mapped[name] = id
                    }
                }
                ids[ns] = mapped
            }
            func kind(_ link: Row) -> String? {
                (link["linkinfo"] as? Row)?["info_kind"] as? String
            }
            guard let bridge = inventory["camswitch"],
                Set(bridge.keys) == ["lo", "br0", "sw1", "sw2", "sw3"],
                let br = bridge["br0"], kind(br) == "bridge"
            else { throw ValidationError("Unexpected private switch") }
            let endpoints = [
                ("camagent", "camera0", ["02:70:00:00:00:01"]),
                ("camclient", "client0", ["02:70:00:00:00:02", "02:70:00:00:00:12"]),
                ("camother", "other0", ["02:70:00:00:00:03"]),
            ]
            for (i, entry) in endpoints.enumerated() {
                let (ns, dev, macs) = entry
                guard let links = inventory[ns], Set(links.keys) == ["lo", dev],
                    let end = links[dev], let sw = bridge["sw\(i+1)"],
                    kind(end) == "veth", kind(sw) == "veth", let mac = end["address"] as? String,
                    macs.contains(mac),
                    end["master"] == nil || end["master"] is NSNull,
                    sw["master"] as? String == "br0",
                    let local = end["ifindex"] as? Int, let remote = sw["ifindex"] as? Int,
                    end["link_index"] as? Int == remote, sw["link_index"] as? Int == local,
                    end["link_netnsid"] as? Int == 40, ids[ns]?["camswitch"] == 40,
                    sw["link_netnsid"] as? Int == 41 + i, ids["camswitch"]?[ns] == 41 + i,
                    (end["flags"] as? [String])?.contains("LOWER_UP") == true
                else { throw ValidationError("Unexpected Ethernet cable: " + dev) }
            }
            guard Set(try fs.contentsOfDirectory(atPath: "/sys/class/net")) == ["lo", "camera0"],
                let index = Int(try text("/sys/class/net/camera0/ifindex")),
                inventory["camagent"]?["camera0"]?["ifindex"] as? Int == index,
                try text("/sys/class/net/camera0/carrier") == "1"
            else { throw ValidationError("Agent sysfs mismatch") }
            return inventory
        }

        func agentIdentity() throws -> ManagedAgentIdentity {
            guard env["WENDY_E2E_DEVICE_ADDRESS"] == "127.0.0.1:50051",
                ["WENDY_E2E_AGENT_ADDRESS", "WENDY_E2E_CLI_ADDRESS", "WENDY_AGENT_SOCKET"]
                    .allSatisfy({ (env[$0] ?? "").isEmpty }),
                let run = env["WENDY_E2E_RUN_DIR"], let bins = env["WENDY_E2E_AGENT_BIN_DIR"]
            else {
                throw ValidationError("Unexpected camera CLI target")
            }
            let agent = try ManagedAgentIdentity(run: run, binaries: bins)
            let config = URL(fileURLWithPath: run).appendingPathComponent("managed-agent/config")
            var info = stat()
            guard try agent.pid == managedAgent(),
                config.path == config.resolvingSymlinksInPath().path,
                agent.config.path == config.path, stat(config.path, &info) == 0, info.st_uid == 0
            else {
                throw ValidationError("Unexpected managed camera configuration")
            }
            return agent
        }

        func serverSockets() throws -> Set<String> {
            var sockets = Set<String>()
            for line in try text("/proc/net/udp").split(separator: "\n").dropFirst() {
                let fields = line.split(whereSeparator: \.isWhitespace)
                guard fields.count > 9 else {
                    throw ValidationError("Malformed Linux UDP socket table")
                }
                if fields[1].hasSuffix(":0043") { sockets.insert("socket:[\(fields[9])]") }
            }
            return sockets
        }

        func addresses() async throws -> [String] {
            let links = try await inventory()
            let addrs = try await rows("camagent", ["addr", "show", "dev", "camera0"])
            guard addrs.count == 1, let row = addrs.first, let link = links["camagent"]?["camera0"],
                row["ifname"] as? String == "camera0",
                row["ifindex"] as? Int == link["ifindex"] as? Int,
                row["address"] as? String == link["address"] as? String,
                let flags = row["flags"] as? [String],
                Set(["UP", "LOWER_UP"]).isSubset(of: flags),
                let entries = row["addr_info"] as? [Row]
            else {
                throw ValidationError("Address dump lost the owned camera interface")
            }
            return try entries.compactMap { entry in
                if entry["family"] as? String == "inet6" { return nil }
                guard entry["family"] as? String == "inet", let ip = entry["local"] as? String,
                    let prefix = entry["prefixlen"] as? Int
                else {
                    throw ValidationError("Invalid camera interface address")
                }
                return "\(ip)/\(prefix)"
            }
        }

        func bind(event: String) async throws {
            let o = try owner()
            guard
                try fs.destinationOfSymbolicLink(atPath: "/proc/self/ns/net") == o.net["camclient"],
                env["interface"] == "client0",
                Set(try fs.contentsOfDirectory(atPath: "/sys/class/net")) == ["lo", "client0"],
                let index = UInt32(try text("/sys/class/net/client0/ifindex")), index != 0,
                index == if_nametoindex("client0")
            else { throw ValidationError("Invalid DHCP client namespace or interface") }
            guard event == "bound" else { return }
            let (ipText, serverText) = try CameraDHCPBinding.addresses(env)
            _ = try await ip(["addr", "add", ipText + "/24", "dev", "client0"])
            try JSONSerialization.data(withJSONObject: ["address": ipText, "server": serverText])
                .write(to: root.appendingPathComponent("bound.json"), options: .withoutOverwriting)
        }
    }
#endif

enum CameraDHCPCallback {
    static let environmentKey = "WENDY_E2E_CAMERA_DHCP_CALLBACK"

    static func isRequested(environment: [String: String]) -> Bool {
        environment[environmentKey] == "1"
    }

    static func event(arguments: [String]) throws -> String {
        guard let event = arguments.first else {
            throw ValidationError("Missing DHCP client event")
        }
        return event
    }
}

#if os(macOS) || os(Linux)
    enum CameraDHCPBinding {
        static func addresses(_ environment: [String: String]) throws -> (String, String) {
            func address(_ key: String) throws -> (String, UInt32) {
                guard let ip = environment[key] else { throw ValidationError("Missing " + key) }
                let octets = ip.split(separator: ".", omittingEmptySubsequences: false).compactMap {
                    UInt8($0)
                }
                guard octets.count == 4, octets.map(String.init).joined(separator: ".") == ip else {
                    throw ValidationError("Invalid " + key)
                }
                return (ip, octets.reduce(0) { ($0 << 8) | UInt32($1) })
            }
            let (ipText, client) = try address("ip")
            let (serverText, server) = try address("serverid")
            let mask = environment["subnet"] ?? ""
            let prefix24 = mask.drop(while: { $0 == "0" }) == "24"
            guard prefix24 || mask == "255.255.255.0" || mask == "0.0.0.255",
                client >> 8 == server >> 8
            else {
                throw ValidationError("Client and server disagree on the /24 segment")
            }
            return (ipText, serverText)
        }
    }
#endif
