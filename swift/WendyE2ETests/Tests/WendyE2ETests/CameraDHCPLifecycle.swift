import Foundation
import WendyE2ETesting

#if os(Linux)
    import CoreFoundation
    import Glibc
#endif

#if os(macOS) || os(Linux)

    /// The peer owns the independent client and packet capture. The scenario owns
    /// the public CLI calls, status transitions and persisted reservation observations.
    struct CameraDHCPLifecycle {
        static let root = URL(fileURLWithPath: "/run/wendy-e2e-camera-dhcp")
        private let cli: WendyE2ESession
        private let wendy: String
        private let tool: String
        private let hostPeer: CameraDHCPPeer

        init(_ cli: WendyE2ESession) throws {
            let env = ProcessInfo.processInfo.environment
            guard let bin = env["WENDY_E2E_CLI_BIN_DIR"], bin.hasPrefix("/"),
                let repo = env["WENDY_E2E_CLI_REPO_DIR"], repo.hasPrefix("/")
            else { throw CameraDHCPExchange.Invalid("Missing absolute camera fixture paths") }
            self.cli = cli
            tool = try URL(fileURLWithPath: WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent()
                .appendingPathComponent("swift-e2e-testing").path
            wendy = bin + "/wendy"
            hostPeer = CameraDHCPPeer(
                cli: cli,
                tool: tool,
                root: Self.root,
                callback: repo + "/swift/WendyE2ETests/Support/camera-dhcp/bound.sh"
            )
        }

        private struct Agent: Decodable {
            let pid: Int
            let config: String

            func permission() throws -> String {
                try String(contentsOfFile: config + "/camera-dhcp-interfaces", encoding: .utf8)
            }

            func permittedInterfaces() throws -> [String] {
                var lines = try permission().components(separatedBy: "\n")
                if lines.last == "" { lines.removeLast() }
                return lines
            }

            private func bootNanos() throws -> Int64 {
                #if os(Linux)
                    var now = timespec()
                    guard clock_gettime(CLOCK_BOOTTIME, &now) == 0 else {
                        throw CameraDHCPExchange.Invalid("Cannot read the Linux boot clock")
                    }
                    return Int64(now.tv_sec) * 1_000_000_000 + Int64(now.tv_nsec)
                #else
                    throw CameraDHCPExchange.Invalid("Linux boot clock required")
                #endif
            }

            func snapshot(server: String) throws -> [String: Any] {
                let file = URL(fileURLWithPath: config + "/camera-dhcp-leases-" + server + ".json")
                guard
                    let saved = try JSONSerialization.jsonObject(with: Data(contentsOf: file))
                        as? [String: Any],
                    let version = saved["version"], let boot = saved["bootId"],
                    let leases = saved["leases"] as? [[String: Any]]
                else { throw CameraDHCPExchange.Invalid("Malformed saved DHCP reservation") }
                let currentBoot = try String(
                    contentsOfFile: "/proc/sys/kernel/random/boot_id",
                    encoding: .utf8
                )
                return [
                    "version": version, "bootId": boot,
                    "currentBoot": currentBoot.trimmingCharacters(in: .newlines),
                    "now": try bootNanos(),
                    "matching": leases.filter { $0["mac"] as? String == "02:70:00:00:00:02" },
                ]
            }
        }

        struct Status: Decodable {
            let interfaces: [Interface]
            let configuration_error: String?
            let interface_error: String?

            struct Interface: Decodable {
                let interface_name: String
                let present, carrier, up: Bool?
                let enabled, serving: Bool
                let state, detail: String
                let ipv4_addresses: [String]?

                private enum CodingKeys: String, CodingKey {
                    case interface_name, present, carrier, up, enabled, serving, state, detail,
                        ipv4_addresses
                }

                init(from decoder: any Decoder) throws {
                    let fields = try decoder.container(keyedBy: CodingKeys.self)
                    interface_name = try fields.decode(String.self, forKey: .interface_name)
                    present = try fields.decodeIfPresent(Bool.self, forKey: .present)
                    carrier = try fields.decodeIfPresent(Bool.self, forKey: .carrier)
                    up = try fields.decodeIfPresent(Bool.self, forKey: .up)
                    // The CLI omits false fields. An explicitly present value must be boolean.
                    enabled =
                        try fields.contains(.enabled) && fields.decode(Bool.self, forKey: .enabled)
                    serving =
                        try fields.contains(.serving) && fields.decode(Bool.self, forKey: .serving)
                    state = try fields.decode(String.self, forKey: .state)
                    detail = try fields.decode(String.self, forKey: .detail)
                    ipv4_addresses = try fields.decodeIfPresent(
                        [String].self,
                        forKey: .ipv4_addresses
                    )
                }
            }
        }

        private struct Binding: Decodable {
            let address, server: String

            func requireCameraPool() throws {
                func octets(_ ip: String) -> [UInt8] {
                    let bytes = ip.split(separator: ".", omittingEmptySubsequences: false)
                        .compactMap { UInt8($0) }
                    return bytes.count == 4 && bytes.map(String.init).joined(separator: ".") == ip
                        ? bytes : []
                }
                let host = octets(server)
                let client = octets(address)
                guard host.count == 4, client.count == 4, host.starts(with: [10, 98]), host[3] == 1,
                    host.prefix(3) == client.prefix(3), (50...149).contains(client[3])
                else {
                    throw CameraDHCPExchange.Invalid(
                        "Unexpected DHCP pool: server \(server), client \(address)"
                    )
                }
            }
        }

        private func command(
            _ executable: String,
            _ args: [String],
            seconds: Int
        ) async throws -> (Int32, Data) {
            try await cli.withProcess(
                executable: executable,
                arguments: args,
                timeoutSeconds: Double(seconds)
            ) { child in
                let exit = try await child.wait(deadline: .now + .seconds(seconds + 2))
                guard exit.code == 0, exit.signal == 0, !exit.timedOut else {
                    let stderr = try await child.stderrSnapshot()
                    throw CameraDHCPExchange.Invalid(
                        "\(args) failed (\(exit)): " + String(decoding: stderr, as: UTF8.self)
                    )
                }
                return (exit.pid, try await Data(child.stdoutSnapshot()))
            }
        }

        @discardableResult
        private func network(_ operation: String) async throws -> Data {
            try await command(tool, ["camera-dhcp-fixture", operation], seconds: 110).1
        }

        private func agent() async throws -> Agent {
            try await JSONDecoder().decode(Agent.self, from: network("agent"))
        }

        private func action(
            _ action: String,
            expecting state: String
        ) async throws -> (Int32, Status.Interface) {
            var args = [
                "--device", "127.0.0.1:50051", "--json", "device", "camera", "dhcp", action,
            ]
            if action != "status" { args.append("camera0") }
            let (pid, data) = try await command(wendy, args, seconds: 10)
            return (pid, try Self.interface(from: data, expecting: state))
        }

        static func interface(from data: Data, expecting state: String) throws -> Status.Interface {
            let status = try JSONDecoder().decode(Status.self, from: data)
            guard status.configuration_error?.isEmpty != false,
                status.interface_error?.isEmpty != false,
                status.interfaces.count == 1, let row = status.interfaces.first,
                row.interface_name == "camera0",
                row.up == true, row.present == true, row.carrier == true, row.state == state,
                !row.detail.isEmpty,
                row.enabled == (state != "disabled"),
                row.serving == (state == "serving")
            else {
                throw CameraDHCPExchange.Invalid(
                    "Unexpected \(state) status: " + String(decoding: data, as: UTF8.self)
                )
            }
            return row
        }

        func boundary(cleanup: Bool) async throws {
            let owner = try await agent()
            if cleanup, try owner.permittedInterfaces() == ["camera0"] {
                _ = try await action("disable", expecting: "disabled")
            }
            try await network("withdrawn")
            guard try owner.permission().trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            else {
                throw CameraDHCPExchange.Invalid("Unexpected camera interface permission")
            }
        }

        private struct Competition: Sendable {
            let pid: Int32
            let state, detail: String
            let granted: [String]
            let lease: Binding
        }

        private func competition(_ owner: Agent) async throws -> Competition {
            let firstAddress = try JSONDecoder().decode(
                Binding.self,
                from: Data(contentsOf: Self.root.appending(path: "bound.json"))
            ).address
            try await hostPeer.freshClient(address: firstAddress, mac: "02:70:00:00:00:12")
            return try await hostPeer.withCompetingServer("competitor") { child in
                guard let foreignOffer = try await hostPeer.client("foreign-offer") else {
                    throw CameraDHCPExchange.Invalid("Foreign server did not produce an offer")
                }
                _ = try JSONDecoder().decode(Binding.self, from: foreignOffer)
                try await network("withdrawn")
                let (pid, blocked) = try await action("status", expecting: "blocked")
                let granted = try owner.permittedInterfaces()
                try await hostPeer.freshClient(
                    address: try JSONDecoder().decode(
                        Binding.self,
                        from: Data(contentsOf: Self.root.appending(path: "bound.json"))
                    ).address,
                    mac: "02:70:00:00:00:12"
                )
                guard let foreignLease = try await hostPeer.client("foreign-only") else {
                    throw CameraDHCPExchange.Invalid("Foreign-only client did not receive a lease")
                }
                let lease = try JSONDecoder().decode(Binding.self, from: foreignLease)
                try await child.write(Array("stop\n".utf8), deadline: .now + .seconds(3))
                let exit = try await child.wait(deadline: .now + .seconds(8))
                guard exit.code == 0, !exit.timedOut, exit.signal == 0 else {
                    throw CameraDHCPExchange.Invalid("Competing server failed to stop: \(exit)")
                }
                return Competition(
                    pid: pid,
                    state: blocked.state,
                    detail: blocked.detail,
                    granted: granted,
                    lease: lease
                )
            }
        }

        func recover() async throws {
            _ = try await agent()
            _ = try await action("disable", expecting: "disabled")
            try await network("withdrawn")
        }

        func run(_ mode: CameraDHCPLease.Mode) async throws -> Data {
            guard ProcessInfo.processInfo.environment["WENDY_E2E_CAMERA_DHCP_CASE"] == mode.rawValue
            else {
                throw CameraDHCPExchange.Invalid("Camera fixture mode mismatch")
            }
            let owner = try await agent()
            let disabled = try await action("status", expecting: "disabled")
            let waiting = try await action("enable", expecting: "waiting")
            let idle = try await JSONDecoder().decode([String].self, from: network("addresses"))
            guard try owner.permittedInterfaces() == ["camera0"], idle.isEmpty else {
                throw CameraDHCPExchange.Invalid("Unexpected camera interface opt-in or address")
            }
            guard let initialLease = try await hostPeer.client("initial") else {
                throw CameraDHCPExchange.Invalid("Initial DHCP client did not receive a lease")
            }
            let first = try JSONDecoder().decode(Binding.self, from: initialLease)
            try first.requireCameraPool()
            let serving = try await action("status", expecting: "serving")
            let addresses = try await JSONDecoder().decode([String].self, from: network("serving"))
            guard addresses == [first.server + "/24"], let cidr = addresses.first,
                let reported = serving.1.ipv4_addresses
            else {
                throw CameraDHCPExchange.Invalid("Missing or unexpected serving address")
            }
            var observations: [String: Any] = [
                "client": first.address, "serverCIDR": cidr, "reportedAddresses": reported,
                "agent": owner.pid,
                "initialSnapshot": try owner.snapshot(server: first.server),
                "competingServer": NSNull(),
            ]
            var calls = [disabled.0, waiting.0, serving.0]
            var states = [disabled.1.state, waiting.1.state, serving.1.state]
            if mode == .competition {
                let other = try await competition(owner)
                calls.append(other.pid)
                states.append(other.state)
                observations["blockedDetail"] = other.detail
                observations["permitted"] = other.granted
                observations["competingClientAddress"] = other.lease.address
                observations["competingServer"] = other.lease.server
            }
            let stopped = try await action("disable", expecting: "disabled")
            try await network("withdrawn")
            guard try owner.permission().trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            else {
                throw CameraDHCPExchange.Invalid("Permission survived disable")
            }
            if mode == .lease {
                try await hostPeer.freshClient(address: first.address, mac: "02:70:00:00:00:12")
                _ = try await hostPeer.client("disabled", noLease: true)
            }
            observations["retainedSnapshot"] = try owner.snapshot(server: first.server)
            observations["states"] = states + [stopped.1.state]
            observations["cli"] = calls + [stopped.0]
            let raw = try JSONSerialization.data(
                withJSONObject: observations,
                options: [.sortedKeys]
            )
            try raw.write(
                to: Self.root.appendingPathComponent("observations.json"),
                options: .withoutOverwriting
            )
            return try CameraDHCPLease.verify(raw, in: Self.root, mode: mode)
        }
    }
#endif
