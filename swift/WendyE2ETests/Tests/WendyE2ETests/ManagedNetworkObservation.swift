import Crypto
import Foundation
import WendyE2ETesting

#if os(Linux)
    import CDispatch
    import CoreFoundation
    import Glibc
#endif

/// Shared Linux task, CNI and network observations for managed app services.
/// The service and bridge app-facts phases use this observer; other lifecycle
/// phases remain in their existing Python drivers.
enum ManagedNetworkObservation {
    struct Service {
        let pid: Int
        let birth: Int
        let shimPID: Int
        let shimBirth: Int
        let netns: Int
        let ip: String
        let subnet: String
        let gateway: String
        let veth: String
        let ifindex: Int
        let bridge: String

        var process: [Int] { [pid, birth] }
        var shim: [Int] { [shimPID, shimBirth] }
        var row: [String: Any] {
            [
                "process": process, "shim": shim, "netns": netns, "ip": ip,
                "subnet": subnet, "gateway": gateway, "veth": veth,
                "ifindex": ifindex, "bridge": bridge,
            ]
        }
    }

    enum Failure: Error, CustomStringConvertible {
        case invalidObservation(String)

        var description: String {
            switch self {
            case .invalidObservation(let reason): reason
            }
        }
    }

    private static func fail(_ message: String) -> Failure { .invalidObservation(message) }

    private static func check(_ condition: Bool, _ message: String) throws {
        guard condition else { throw fail(message) }
    }

    private static func object(_ value: Any?, _ name: String) throws -> [String: Any] {
        guard let value = value as? [String: Any] else { throw fail("malformed \(name)") }
        return value
    }

    private static func rows(_ value: Any?, _ name: String) throws -> [[String: Any]] {
        guard let value = value as? [[String: Any]] else { throw fail("malformed \(name)") }
        return value
    }

    static func parseIPv4(_ value: String) throws -> UInt32 {
        let parts = value.split(separator: ".")
        guard parts.count == 4 else { throw fail("invalid IPv4 address \(value)") }
        var result: UInt32 = 0
        for part in parts {
            guard let octet = UInt32(part), octet <= 255, String(octet) == part else {
                throw fail("invalid IPv4 address \(value)")
            }
            result = (result << 8) | octet
        }
        return result
    }

    static func bridgeName(for app: String) -> String {
        let digest = SHA256.hash(data: Data(app.utf8)).map { String(format: "%02x", $0) }.joined()
        return "wendy-" + String(digest.prefix(8))
    }

    #if os(Linux)
        static func command(
            _ cli: WendyE2ESession,
            _ executable: String,
            _ arguments: [String],
            timeout: Double = 10
        ) async throws -> String {
            try await cli.withProcess(
                executable: executable,
                arguments: arguments,
                capture: .boundedTranscript,
                timeoutSeconds: timeout,
                terminationGraceSeconds: 1,
                recording: .privateCommand
            ) { process in
                let deadline = ContinuousClock.now.advanced(by: .seconds(timeout))
                var output = Data()
                while let chunk = try await process.readStdout(deadline: deadline) {
                    output.append(contentsOf: chunk)
                }
                let exit = try await process.wait(deadline: deadline)
                guard exit.isSuccess else {
                    let stderr = String(decoding: try await process.stderrSnapshot(), as: UTF8.self)
                    throw fail("\(executable) exited \(exit.code): \(stderr)")
                }
                guard let text = String(data: output, encoding: .utf8) else {
                    throw fail("\(executable) returned non-UTF-8 output")
                }
                return text.trimmingCharacters(in: .whitespacesAndNewlines)
            }
        }

        private static func json(_ text: String, _ name: String) throws -> Any {
            do { return try JSONSerialization.jsonObject(with: Data(text.utf8)) } catch {
                throw fail("invalid \(name) JSON: \(error)")
            }
        }

        private static func readText(_ path: String) throws -> String {
            do { return try String(contentsOfFile: path, encoding: .utf8) } catch {
                throw fail("cannot read \(path): \(error)")
            }
        }

        private static func linkTarget(_ path: String) throws -> String {
            do { return try FileManager.default.destinationOfSymbolicLink(atPath: path) } catch {
                throw fail("cannot read symlink \(path): \(error)")
            }
        }

        static func namespaceInode(_ pid: Int, _ name: String) throws -> Int {
            var info = stat()
            guard stat("/proc/\(pid)/ns/\(name)", &info) == 0 else {
                throw fail("cannot stat \(pid) \(name) namespace: \(errno)")
            }
            return Int(info.st_ino)
        }

        static func servicePIDs(
            _ cli: WendyE2ESession,
            app: String,
            services: Set<String>
        ) async throws -> [String: Int] {
            let ctr = ["--address", "/run/containerd/containerd.sock", "--namespace", "default"]
            let output = try await command(cli, "ctr", ctr + ["tasks", "ls"])
            return try HTTPAppFixture.managedServicePIDs(output, app: app, roles: services)
        }

        static func serviceNetwork(
            _ cli: WendyE2ESession,
            app: String,
            service: String,
            pid: Int,
            bridgeInternet: Bool
        ) async throws -> Service {
            let name = app + "_" + service
            let ctr = ["--address", "/run/containerd/containerd.sock", "--namespace", "default"]
            try check(pid > 1, "invalid task PID: \(name)")
            let info = try object(
                json(
                    await command(cli, "ctr", ctr + ["containers", "info", name]),
                    "container info"
                ),
                "container info"
            )
            let labels = try object(info["Labels"], "container labels")
            try check(labels["sh.wendy/app.id"] as? String == app, "incorrect task owner: \(name)")
            try check(
                labels["sh.wendy/service"] as? String == service,
                "incorrect service task: \(name)"
            )
            try check(
                labels["sh.wendy/isolation"] as? String == "isolated",
                "incorrect isolation: \(name)"
            )

            let status = try readText("/proc/\(pid)/status")
            guard
                let capLine = status.split(whereSeparator: \.isNewline).first(where: {
                    $0.hasPrefix("CapEff:")
                }),
                let capabilities = UInt64(
                    capLine.dropFirst("CapEff:".count).trimmingCharacters(in: .whitespaces),
                    radix: 16
                )
            else { throw fail("missing effective capabilities: \(name)") }
            try check(capabilities & (1 << 12) == 0, "unexpected CAP_NET_ADMIN: \(name)")

            let statFields: [Substring] = try {
                let text = try readText("/proc/\(pid)/stat")
                guard let close = text.lastIndex(of: ")") else {
                    throw fail("malformed /proc stat for \(pid)")
                }
                return text[text.index(after: close)...].split(whereSeparator: \.isWhitespace)
            }()
            guard statFields.count > 1, let shimPID = Int(statFields[1]), shimPID > 1 else {
                throw fail("missing shim process: \(name)")
            }
            let shimPath = try linkTarget("/proc/\(shimPID)/exe")
            try check(
                URL(fileURLWithPath: shimPath).lastPathComponent == "containerd-shim-runc-v2",
                "unexpected shim executable: \(shimPath)"
            )
            let selfPID = Int(getpid())
            try check(
                try namespaceInode(shimPID, "net") == namespaceInode(selfPID, "net"),
                "shim is outside runtime network namespace"
            )
            try check(
                try namespaceInode(shimPID, "pid") == namespaceInode(selfPID, "pid"),
                "shim is outside runtime PID namespace"
            )

            let taskBirth = try Int(exactly: HTTPAppFixture.taskStartTicks(pid))
            let shimBirth = try Int(exactly: HTTPAppFixture.taskStartTicks(shimPID))
            guard let taskBirth, let shimBirth else { throw fail("invalid process birth: \(name)") }
            let netns = try namespaceInode(pid, "net")
            let taskReceipt =
                "{\"process\":[\(pid),\(taskBirth)],\"shim\":[\(shimPID),\(shimBirth)],\"netns\":\(netns)}"
            try await LocalCLIAssertions.write(cli, path: name + ".task.json", text: taskReceipt)

            let addresses = try rows(
                json(
                    await command(
                        cli,
                        "nsenter",
                        [
                            "-t", String(pid), "-n", "ip", "-j", "-4", "address", "show",
                            "dev", "eth0",
                        ]
                    ),
                    "app address"
                ),
                "app address"
            )
            guard addresses.count == 1,
                let assigned = addresses[0]["addr_info"] as? [[String: Any]], assigned.count == 1,
                let ip = assigned[0]["local"] as? String,
                let prefix = assigned[0]["prefixlen"] as? Int,
                (0...32).contains(prefix)
            else { throw fail("unexpected app eth0 address") }
            let ipNumber = try parseIPv4(ip)
            let mask = prefix == 0 ? UInt32(0) : UInt32.max << (32 - prefix)
            let subnetNumber = ipNumber & mask
            let subnet =
                "\((0..<4).map { String((subnetNumber >> (24 - $0 * 8)) & 0xff) }.joined(separator: "."))/\(prefix)"

            let leasePath = "/run/wendy/cni/\(app)/wendy-\(app)/\(ip)"
            let lease = try readText(leasePath).split(whereSeparator: \.isNewline).map(String.init)
            try check(lease == [name, "eth0"], "wrong IPAM owner for \(ip)")
            let iflinkText = try readText("/proc/\(pid)/root/sys/class/net/eth0/iflink")
                .trimmingCharacters(in: .whitespacesAndNewlines)
            guard let iflink = Int(iflinkText) else { throw fail("invalid app veth iflink") }
            let links = try rows(
                json(await command(cli, "ip", ["-j", "link"]), "runtime links"),
                "runtime links"
            )
            let peerRows = links.filter { ($0["ifindex"] as? Int) == iflink }
            guard peerRows.count == 1, let peer = peerRows.first,
                let veth = peer["ifname"] as? String,
                let bridge = peer["master"] as? String
            else { throw fail("missing unique runtime veth peer") }
            let bridgeRows = try rows(
                json(
                    await command(cli, "ip", ["-j", "-4", "address", "show", "dev", bridge]),
                    "bridge address"
                ),
                "bridge address"
            )
            guard bridgeRows.count == 1,
                let bridgeAddresses = bridgeRows[0]["addr_info"] as? [[String: Any]]
            else {
                throw fail("malformed bridge address")
            }
            let gateways = try bridgeAddresses.compactMap { row -> String? in
                guard let address = row["local"] as? String else {
                    throw fail("malformed bridge address row")
                }
                let number = try parseIPv4(address)
                return number & mask == subnetNumber ? address : nil
            }
            guard gateways.count == 1 else {
                throw fail("expected one bridge gateway for app subnet")
            }
            let gateway = gateways[0]
            let runtimeNamespace = try namespaceInode(selfPID, "net")
            try check(netns != runtimeNamespace, "app shares runtime network namespace")
            try check(
                prefix == 28 && (ipNumber & 0xff00_0000) == 0x0a00_0000,
                "unexpected app subnet"
            )

            if bridgeInternet {
                let defaults = try rows(
                    json(
                        await command(
                            cli,
                            "nsenter",
                            [
                                "-t", String(pid), "-n", "ip", "-j", "-4", "route", "show",
                                "default",
                            ]
                        ),
                        "app default route"
                    ),
                    "app default route"
                )
                guard defaults.count == 1 else { throw fail("unexpected app default route count") }
                try check(
                    defaults[0]["gateway"] as? String == gateway
                        && defaults[0]["dev"] as? String == "eth0",
                    "bridge default route does not use its owned gateway"
                )
            } else {
                for family in ["-4", "-6"] {
                    let routes = try rows(
                        json(
                            await command(
                                cli,
                                "nsenter",
                                [
                                    "-t", String(pid), "-n", "ip", "-j", family, "route",
                                    "show", "table", "all",
                                ]
                            ),
                            "app routes"
                        ),
                        "app routes"
                    )
                    try check(
                        !routes.contains {
                            let destination = $0["dst"] as? String
                            let routeType = ($0["type"] as? String) ?? "unicast"
                            return ["default", "0.0.0.0/0", "::/0"].contains(destination ?? "")
                                && routeType == "unicast"
                        },
                        "unexpected \(family) default route"
                    )
                }
            }

            return Service(
                pid: pid,
                birth: taskBirth,
                shimPID: shimPID,
                shimBirth: shimBirth,
                netns: netns,
                ip: ip,
                subnet: subnet,
                gateway: gateway,
                veth: veth,
                ifindex: iflink,
                bridge: bridge
            )
        }

    #else
        static func command(
            _ cli: WendyE2ESession,
            _ executable: String,
            _ arguments: [String],
            timeout: Double = 10
        ) async throws -> String {
            throw Failure.invalidObservation("managed app observation requires a Linux CLI host")
        }

        static func servicePIDs(
            _ cli: WendyE2ESession,
            app: String,
            services: Set<String>
        ) async throws -> [String: Int] {
            throw Failure.invalidObservation("managed app observation requires a Linux CLI host")
        }

        static func serviceNetwork(
            _ cli: WendyE2ESession,
            app: String,
            service: String,
            pid: Int,
            bridgeInternet: Bool
        ) async throws -> Service {
            throw Failure.invalidObservation("managed app observation requires a Linux CLI host")
        }
    #endif
}
