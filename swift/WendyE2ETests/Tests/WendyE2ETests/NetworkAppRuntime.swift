import Foundation
import WendyE2ETesting

#if os(Linux)
    import Crypto
    import CoreFoundation
    import Glibc
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

enum NetworkAppRuntime {
    enum Failure: Error, CustomStringConvertible {
        case invalidObservation(String)

        var description: String {
            switch self {
            case .invalidObservation(let reason): reason
            }
        }
    }

    private struct TaskReceipt: Decodable {
        let process: [Int]
        let shim: [Int]
    }

    private struct ObservedTask {
        let pid: Int
        let process: [Int]
        let netns: Int
    }

    struct SavedService: Decodable, Equatable {
        let process: [Int]
        let netns: Int
        let ip: String
        let ifindex: Int
    }

    private static func fail(_ message: String) -> Failure { .invalidObservation(message) }

    private static func require(_ condition: Bool, _ message: String) throws {
        guard condition else { throw fail(message) }
    }

    private static func hasProcessIdentity(_ identity: [Int]) -> Bool {
        identity.count == 2 && identity[0] > 1 && identity[1] > 0
    }

    static func processIdentities(in text: String) throws -> [[Int]] {
        let receipt: TaskReceipt
        do { receipt = try JSONDecoder().decode(TaskReceipt.self, from: Data(text.utf8)) } catch {
            throw fail("invalid task receipt: \(error)")
        }
        let identities = [receipt.process, receipt.shim]
        guard identities.allSatisfy(hasProcessIdentity) else {
            throw fail("invalid task process identity")
        }
        return identities
    }

    static func runningTaskPID(in text: String, named name: String) throws -> Int {
        let rows = text.split(whereSeparator: \.isNewline).map {
            $0.split(whereSeparator: \.isWhitespace).map(String.init)
        }
        guard rows.first == ["TASK", "PID", "STATUS"] else {
            throw fail("unknown containerd task inventory")
        }
        let matches = rows.dropFirst().filter { $0.first == name }
        guard matches.count == 1, let row = matches.first, row.count == 3,
            let pid = Int(row[1]), pid > 1, row[2] == "RUNNING"
        else { throw fail("expected one running task named \(name)") }
        return pid
    }

    static func taskNames(in text: String) throws -> Set<String> {
        let rows = text.split(whereSeparator: \.isNewline)
        guard
            rows.first?.split(whereSeparator: \.isWhitespace).map(String.init)
                == ["TASK", "PID", "STATUS"]
        else { throw fail("unknown private containerd inventory") }
        return try Set(rows.dropFirst().map { row in
            let fields = row.split(whereSeparator: \.isWhitespace)
            guard fields.count == 3, Int(fields[1]) != nil else {
                throw fail("malformed private containerd task row: \(row)")
            }
            return String(fields[0])
        })
    }

    static func savedServices(in text: String) throws -> [String: SavedService] {
        let services: [String: SavedService]
        do {
            services = try JSONDecoder().decode(
                [String: SavedService].self,
                from: Data(text.utf8)
            )
        } catch { throw fail("invalid saved network state: \(error)") }
        guard
            services.values.allSatisfy({ service in
                hasProcessIdentity(service.process)
                    && service.netns > 0 && !service.ip.isEmpty && service.ifindex > 0
            })
        else {
            throw fail("invalid saved service identity")
        }
        return services
    }

    static func verifyHost(_ cli: WendyE2ESession, app: String) async throws {
        #if os(Linux)
            _ = try await observeTask(cli, app: app, sharesRuntimeNetwork: true)
        #else
            throw fail("network task observation requires Linux")
        #endif
    }

    static func verifyOffline(_ cli: WendyE2ESession, app: String) async throws {
        #if os(Linux)
            let task = try await observeTask(cli, app: app, sharesRuntimeNetwork: false)

            let links = try await ManagedNetworkObservation.command(
                cli,
                "nsenter",
                ["-t", String(task.pid), "-n", "ip", "-j", "link"]
            )
            let linkRows = try networkRows(links, named: "offline interfaces")
            try require(
                linkRows.compactMap { $0["ifname"] as? String } == ["lo"],
                "offline task must have loopback only"
            )

            for family in ["-4", "-6"] {
                let routes = try await ManagedNetworkObservation.command(
                    cli,
                    "nsenter",
                    [
                        "-t", String(task.pid), "-n", "ip", "-j", family, "route", "show",
                        "table", "all",
                    ]
                )
                let routeRows = try networkRows(routes, named: "offline \(family) routes")
                try require(
                    !routeRows.contains {
                        let destination = $0["dst"] as? String
                        let routeType = ($0["type"] as? String) ?? "unicast"
                        return ["default", "0.0.0.0/0", "::/0"].contains(destination ?? "")
                            && routeType == "unicast"
                    },
                    "unexpected \(family) default route"
                )
            }

            try await waitForOfflineListener(task)
            let current = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                [
                    "--address", "/run/containerd/containerd.sock", "--namespace", "default",
                    "tasks", "ls",
                ]
            )
            try require(
                try runningTaskPID(in: current, named: app) == task.pid,
                "offline task was replaced before attach"
            )
        #else
            throw fail("offline task observation requires Linux")
        #endif
    }

    static func verifyRetired(
        _ cli: WendyE2ESession,
        app: String,
        removed: Bool
    ) async throws {
        #if os(Linux)
            guard cli.machine.isLocal && cli.machine.os == .linux else {
                throw fail("network lifecycle verification requires a local Linux CLI")
            }
            let prefix = [
                "--address", "/run/containerd/containerd.sock", "--namespace", "default",
            ]
            let taskOutput = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["tasks", "ls"]
            )
            let taskNames = try taskNames(in: taskOutput)
            let containerOutput = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["containers", "ls", "-q"]
            )
            let containers = Set(
                containerOutput.split(whereSeparator: \.isNewline).map(String.init)
            )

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
            let ruleText = try await ManagedNetworkObservation.command(
                cli,
                "ip",
                ["-j", "-4", "rule", "show"]
            )
            let rules = try networkRows(ruleText, named: "IPv4 policy rules")
            let linkText = try await ManagedNetworkObservation.command(cli, "ip", ["-j", "link"])
            let links = try networkRows(linkText, named: "runtime links")
            let namespaceText = try await ManagedNetworkObservation.command(
                cli,
                "lsns",
                ["-rn", "-t", "net", "-o", "NS"]
            )
            let namespaces = try Set(namespaceText.split(whereSeparator: \.isNewline).map { row in
                guard let inode = Int(row) else {
                    throw fail("malformed network namespace row: \(row)")
                }
                return inode
            })
            try require(
                namespaces.contains(
                    try ManagedNetworkObservation.namespaceInode(Int(getpid()), "net")
                ),
                "incomplete namespace inventory"
            )

            guard let workingDirectory = cli.workingDirectory else {
                throw fail("missing network scenario working directory")
            }
            let statePath = URL(fileURLWithPath: workingDirectory)
                .appendingPathComponent(app)
                .appendingPathComponent("network.json").path
            let saved: [String: SavedService]
            if FileManager.default.fileExists(atPath: statePath) {
                let stateData: Data
                do { stateData = try Data(contentsOf: URL(fileURLWithPath: statePath)) } catch {
                    throw fail("cannot read saved network state: \(error)")
                }
                guard let stateText = String(data: stateData, encoding: .utf8) else {
                    throw fail("saved network state is not UTF-8")
                }
                saved = try Self.savedServices(in: stateText)
            } else {
                saved = [:]
            }

            let cni = "/run/wendy/cni"
            let services = ["api", "worker"]
            for service in services {
                let name = app + "_" + service
                try require(!taskNames.contains(name), "residual task: \(name)")
                try require(
                    containers.contains(name) != removed,
                    "unexpected container inventory: \(name)"
                )
                try require(
                    !pathExists("/run/wendy/netns/\(name)"),
                    "residual namespace mount: \(name)"
                )

                let owner = "wendy-\(app)/\(name)/eth0"
                let ownerDigest = SHA256.hash(data: Data(owner.utf8))
                    .map { String(format: "%02x", $0) }.joined()
                let chainInput = Data(("wendy-" + app + name).utf8)
                let chainDigest = SHA512.hash(data: chainInput)
                    .map { String(format: "%02x", $0) }.joined()
                try require(
                    !nat.contains("CNI-" + String(chainDigest.prefix(24))) && !nat.contains(name),
                    "residual NAT rules: \(name)"
                )
                try require(!filter.contains(ownerDigest), "residual filter rules: \(name)")
                try require(
                    !FileManager.default.fileExists(
                        atPath: "\(cni)/bridge-internet/\(ownerDigest).json"
                    ),
                    "residual bridge grant: \(name)"
                )

                if let row = saved[service] {
                    try require(!namespaces.contains(row.netns), "residual app namespace: \(name)")
                    try require(
                        !rules.contains {
                            $0["priority"] as? Int == 18_863
                                && [row.ip, row.ip + "/32"].contains($0["dst"] as? String ?? "")
                        },
                        "residual app reply rule: \(name)"
                    )
                    try require(
                        !links.contains { $0["ifindex"] as? Int == row.ifindex },
                        "residual veth: \(name)"
                    )
                    try await waitForRetirement(row.process, label: "\(name) process")
                }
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
                "bridge still has an attached interface: \(bridge)"
            )
        #else
            throw fail("network lifecycle verification requires Linux")
        #endif
    }

    static func verifyEmpty(_ cli: WendyE2ESession) async throws {
        #if os(Linux)
            guard cli.machine.isLocal && cli.machine.os == .linux else {
                throw fail("network cleanup verification requires a local Linux CLI")
            }
            let prefix = ["--address", "/run/containerd/containerd.sock", "--namespace", "default"]
            let taskOutput = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["tasks", "ls"]
            )
            try requireNoTasks(taskOutput)
            let containerOutput = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                prefix + ["containers", "ls", "-q"]
            )
            try require(
                containerOutput.isEmpty,
                "residual containerd containers"
            )

            guard let workingDirectory = cli.workingDirectory else {
                throw fail("missing network scenario working directory")
            }
            let receipts = try FileManager.default.contentsOfDirectory(
                atPath: workingDirectory
            ).filter { $0.hasSuffix(".task.json") }
            for name in receipts {
                let path = URL(fileURLWithPath: workingDirectory).appendingPathComponent(name)
                let text: String
                do { text = try String(contentsOf: path, encoding: .utf8) } catch {
                    throw fail("cannot read task receipt \(name): \(error)")
                }
                for (label, saved) in zip(["task", "shim"], try processIdentities(in: text)) {
                    try await waitForRetirement(saved, label: "\(name) \(label)")
                }
            }

            for port in [18080, 8080] {
                let listeners = try await ManagedNetworkObservation.command(
                    cli,
                    "ss",
                    ["-H", "-lnt", "sport = :\(port)"]
                )
                try require(
                    listeners.isEmpty,
                    "residual listener on port \(port)"
                )
            }
        #else
            throw fail("network cleanup verification requires Linux")
        #endif
    }

    #if os(Linux)
        private static func pathExists(_ path: String) -> Bool {
            var value = stat()
            return lstat(path, &value) == 0
        }

        private static func observeTask(
            _ cli: WendyE2ESession,
            app: String,
            sharesRuntimeNetwork: Bool
        ) async throws -> ObservedTask {
            let ctr = ["--address", "/run/containerd/containerd.sock", "--namespace", "default"]
            let tasks = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                ctr + ["tasks", "ls"]
            )
            let pid = try runningTaskPID(in: tasks, named: app)
            let info = try await ManagedNetworkObservation.command(
                cli,
                "ctr",
                ctr + ["containers", "info", app]
            )
            let container: [String: Any]
            do {
                container =
                    try JSONSerialization.jsonObject(with: Data(info.utf8))
                    as? [String: Any] ?? [:]
            } catch { throw fail("invalid container info for \(app): \(error)") }
            guard let labels = container["Labels"] as? [String: String] else {
                throw fail("missing container labels for \(app)")
            }
            try require(labels["sh.wendy/app.id"] == app, "incorrect task owner: \(app)")
            try require(
                labels["sh.wendy/service", default: ""] == "",
                "unexpected service task: \(app)"
            )

            let status = try String(contentsOfFile: "/proc/\(pid)/status", encoding: .utf8)
            guard
                let capabilityLine = status.split(whereSeparator: \.isNewline).first(where: {
                    $0.hasPrefix("CapEff:")
                }),
                let capabilities = UInt64(
                    capabilityLine.dropFirst("CapEff:".count).trimmingCharacters(in: .whitespaces),
                    radix: 16
                )
            else { throw fail("missing effective capabilities for \(app)") }
            try require(capabilities & (1 << 12) == 0, "unexpected CAP_NET_ADMIN: \(app)")

            let stat = try processStat(pid)
            guard stat.count > 1, let shimPID = Int(stat[1]), shimPID > 1 else {
                throw fail("missing shim process for \(app)")
            }
            let shimPath: String
            do {
                shimPath = try FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/\(shimPID)/exe"
                )
            } catch { throw fail("cannot read shim executable for \(app): \(error)") }
            try require(
                URL(fileURLWithPath: shimPath).lastPathComponent == "containerd-shim-runc-v2",
                "unexpected shim for \(app)"
            )
            let runtimePID = Int(getpid())
            let runtimeNetns = try ManagedNetworkObservation.namespaceInode(runtimePID, "net")
            let runtimePidns = try ManagedNetworkObservation.namespaceInode(runtimePID, "pid")
            try require(
                try ManagedNetworkObservation.namespaceInode(shimPID, "net") == runtimeNetns
                    && ManagedNetworkObservation.namespaceInode(shimPID, "pid") == runtimePidns,
                "unexpected shim namespace for \(app)"
            )
            let processBirth = try Int(exactly: HTTPAppFixture.taskStartTicks(pid))
            let shimBirth = try Int(exactly: HTTPAppFixture.taskStartTicks(shimPID))
            guard let processBirth, let shimBirth else {
                throw fail("invalid process birth: \(app)")
            }
            let netns = try ManagedNetworkObservation.namespaceInode(pid, "net")
            try require(
                (netns == runtimeNetns) == sharesRuntimeNetwork,
                sharesRuntimeNetwork
                    ? "host task has a private namespace"
                    : "offline task shares runtime network"
            )

            let receipt: [String: Any] = [
                "process": [pid, processBirth], "shim": [shimPID, shimBirth], "netns": netns,
            ]
            let data = try JSONSerialization.data(
                withJSONObject: receipt,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
            try await LocalCLIAssertions.write(
                cli,
                path: app + ".task.json",
                text: String(decoding: data, as: UTF8.self)
            )
            return ObservedTask(pid: pid, process: [pid, processBirth], netns: netns)
        }

        private static func processStat(_ pid: Int) throws -> [Substring] {
            let text: String
            do { text = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8) } catch {
                throw fail("cannot read process stat for \(pid): \(error)")
            }
            guard let close = text.lastIndex(of: ")") else {
                throw fail("malformed process stat for \(pid)")
            }
            return text[text.index(after: close)...].split(whereSeparator: \.isWhitespace)
        }

        private static func networkRows(
            _ text: String,
            named name: String
        ) throws -> [[String: Any]] {
            do {
                guard
                    let rows = try JSONSerialization.jsonObject(with: Data(text.utf8))
                        as? [[String: Any]]
                else { throw fail("malformed \(name)") }
                return rows
            } catch let error as Failure { throw error } catch {
                throw fail("invalid \(name) JSON: \(error)")
            }
        }

        private static func waitForOfflineListener(_ task: ObservedTask) async throws {
            let proc = "/proc/\(task.pid)"
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
            while ContinuousClock.now < deadline {
                try require(
                    try currentIdentity(task.pid) == task.process
                        && ManagedNetworkObservation.namespaceInode(task.pid, "net") == task.netns,
                    "offline task identity changed during listener observation"
                )
                let table = try String(contentsOfFile: proc + "/net/tcp", encoding: .utf8)
                let listeners = table.split(whereSeparator: \.isNewline).dropFirst().compactMap {
                    line -> String? in
                    let fields = line.split(whereSeparator: \.isWhitespace)
                    guard fields.count > 9, fields[1] == "00000000:1F90", fields[3] == "0A" else {
                        return nil
                    }
                    return "socket:[\(fields[9])]"
                }
                if !listeners.isEmpty {
                    let descriptors: [String]
                    do {
                        descriptors = try FileManager.default.contentsOfDirectory(
                            atPath: proc + "/fd"
                        )
                    } catch { throw fail("cannot list offline task descriptors: \(error)") }
                    for descriptor in descriptors {
                        let target: String
                        do {
                            target = try FileManager.default.destinationOfSymbolicLink(
                                atPath: proc + "/fd/" + descriptor
                            )
                        } catch { continue }
                        if listeners.contains(target) {
                            try require(
                                try currentIdentity(task.pid) == task.process
                                    && ManagedNetworkObservation.namespaceInode(task.pid, "net")
                                        == task.netns,
                                "offline task changed during listener observation"
                            )
                            return
                        }
                    }
                }
                try await Task.sleep(for: .milliseconds(50))
            }
            throw fail("offline task \(task.pid) did not own a listener on port 8080")
        }

        private static func currentIdentity(_ pid: Int) throws -> [Int]? {
            let path = "/proc/\(pid)"
            guard FileManager.default.fileExists(atPath: path) else { return nil }
            do {
                guard let ticks = Int(exactly: try HTTPAppFixture.taskStartTicks(pid)) else {
                    throw fail("invalid process birth time for \(pid)")
                }
                return [pid, ticks]
            } catch {
                guard !FileManager.default.fileExists(atPath: path) else { throw error }
                return nil
            }
        }

        private static func waitForRetirement(_ saved: [Int], label: String) async throws {
            for _ in 0..<20 {
                let current = try currentIdentity(saved[0])
                try require(current != saved, "surviving \(label) process \(saved[0])")
                if current != saved { return }
                try await Task.sleep(for: .milliseconds(100))
            }
            throw fail("\(label) process \(saved[0]) survived removal")
        }

        private static func requireNoTasks(_ output: String) throws {
            let rows = output.split(whereSeparator: \.isNewline)
            guard
                rows.first?.split(whereSeparator: \.isWhitespace).map(String.init)
                    == ["TASK", "PID", "STATUS"]
            else { throw fail("unknown private containerd task inventory") }
            try require(rows.count == 1, "residual containerd tasks")
        }
    #endif
}
