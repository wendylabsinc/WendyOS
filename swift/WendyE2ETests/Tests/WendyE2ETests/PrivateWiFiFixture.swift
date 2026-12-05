#if os(Linux) || os(macOS)
    import CoreFoundation
    import Crypto
    import Foundation
    import Testing
    import WendyE2ETesting

    struct PrivateWiFiFixture: Sendable {
        static let root = URL(fileURLWithPath: "/run/wendy-e2e-wifi", isDirectory: true)
        let cli: WendyE2ESession
        let secured, open: String

        static func checked(_ cli: WendyE2ESession) async throws -> Self {
            guard WendyE2EMachine.current.os == .linux, WendyE2EMachine.cli.isLocal,
                WendyE2EMachine.agent.isLocal,
                WendyE2EEnvironment.deviceAddress == "127.0.0.1:50051",
                WendyE2EEnvironment.isolation == .perTest, !WendyE2EEnvironment.parallel,
                ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] == nil,
                root.resolvingSymlinksInPath().path == root.path
            else { throw AppTerminalError("Wi-Fi requires the local private Linux fixture") }
            let files = FileManager.default
            let attrs = try files.attributesOfItem(atPath: root.path)
            guard attrs[.type] as? FileAttributeType == .typeDirectory,
                attrs[.ownerAccountID] as? Int == 0, attrs[.posixPermissions] as? Int == 0o700,
                let run = WendyE2EEnvironment.runDirectory
            else { throw AppTerminalError("Private Wi-Fi fixture ownership mismatch") }
            func read(_ path: URL) throws -> String {
                try String(contentsOf: path, encoding: .utf8).trimmingCharacters(
                    in: .whitespacesAndNewlines
                )
            }
            let pid = try read(
                URL(fileURLWithPath: run).appendingPathComponent("managed-agent/pid")
            )
            guard let id = Int32(pid), id > 1, String(id) == pid else {
                throw AppTerminalError("Invalid Agent PID")
            }
            func ns(_ who: String, _ key: String) throws -> String {
                try files.destinationOfSymbolicLink(atPath: "/proc/\(who)/ns/\(key)")
            }
            let net = try ns("self", "net")
            guard try net == read(root.appendingPathComponent("client-netns")),
                try net != read(root.appendingPathComponent("guest-netns")),
                try net == ns(pid, "net"),
                try ns("self", "mnt") == ns(pid, "mnt"),
                try files.contentsOfDirectory(atPath: "/sys/class/ieee80211") == ["wq-client"],
                try Set(files.contentsOfDirectory(atPath: "/sys/class/net")) == ["lo", "wqclient"]
            else { throw AppTerminalError("Private client namespace or radio mismatch") }
            let bus = try await cli.run(
                executable: "/usr/bin/stat",
                arguments: ["-Lc", "%d:%i", "/run/dbus/system_bus_socket"],
                timeoutSeconds: 5
            )
            try bus.requireSuccess()
            guard
                try bus.stdout.trimmingCharacters(in: .newlines)
                    == read(root.appendingPathComponent("bus-identity"))
            else { throw AppTerminalError("Private bus mismatch") }
            for family in ["-4", "-6"] {
                let route = try await cli.run(
                    executable: "ip",
                    arguments: [family, "route", "show", "default"],
                    timeoutSeconds: 5
                )
                try route.requireSuccess()
                guard route.stdout.isEmpty else {
                    throw AppTerminalError("Unexpected client default route")
                }
            }
            let tag = try String(contentsOf: root.appendingPathComponent("tag"), encoding: .utf8)
            guard tag.utf8.count == 8,
                tag.range(of: #"^[a-f0-9]{8}$"#, options: .regularExpression) != nil
            else { throw AppTerminalError("Unexpected private Wi-Fi tag") }
            return Self(cli: cli, secured: "WQ-" + tag + "-A", open: "WQ-" + tag + "-B")
        }

        func passphrase() throws -> [UInt8] {
            let bytes = Array(try Data(contentsOf: Self.root.appendingPathComponent("passphrase")))
            guard bytes.count == 40,
                bytes.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) })
            else { throw AppTerminalError("Invalid synthetic Wi-Fi input") }
            return bytes
        }

        func observe(_ action: String) async throws {
            let result = try await cli.run(
                executable: "/usr/bin/python3",
                arguments: ["-I", Self.root.appendingPathComponent("association.py").path, action],
                timeoutSeconds: 30,
                recording: .privateCommand
            )
            guard result.status.isSuccess && !result.timedOut else {
                throw AppTerminalError("Private Wi-Fi observer failed: " + action)
            }
            if action == "profiles-removed" { return }
            let bytes = try passphrase()
            let hash = SHA256.hash(data: bytes).map { String(format: "%02x", $0) }.joined()
            let raw = Data(result.stdout.utf8)
            guard raw.range(of: Data(bytes)) == nil, !result.stdout.contains(hash) else {
                throw AppTerminalError("Private Wi-Fi observer disclosed fixture material")
            }
            let dir = try #require(cli.recorder?.testDirectoryPath)
            var proof: Data
            if action == "secured" || action == "open" {
                let lines = result.stdout.split(separator: "\n").filter {
                    $0.hasPrefix("{\"apReceipt\":")
                }
                guard lines.count == 1 else {
                    throw AppTerminalError("Missing or repeated AP proof")
                }
                proof = Data(lines[0].utf8)
                let object = try WendyFixtureJSON.object(proof, requireUniqueKeys: true)
                guard
                    Set(object.keys) == [
                        "apReceipt", "ssid", "secure", "bssid", "station", "dhcp", "nonce",
                    ],
                    let ap = object["apReceipt"] as? [String: Any],
                    Set(ap.keys) == ["challengeSHA256", "peer", "interface"],
                    let nonce = object["nonce"] as? [String: Any],
                    Set(nonce.keys) == [
                        "challengeSHA256", "responseBytes", "client", "peer", "interface",
                    ]
                else { throw AppTerminalError("Unexpected AP receipt fields") }
                let row = try JSONDecoder().decode(AP.self, from: proof)
                let secure = action == "secured"
                guard row.secure == secure, row.ssid == (secure ? secured : open),
                    row.nonce.interface == "wqclient",
                    row.apReceipt.interface == (secure ? "wqwpa" : "wqopen"),
                    row.nonce.responseBytes == 35,
                    row.dhcp == row.nonce.client, row.dhcp == row.apReceipt.peer,
                    row.nonce.challengeSHA256 == row.apReceipt.challengeSHA256,
                    row.nonce.challengeSHA256.range(
                        of: #"^[0-9a-f]{64}$"#,
                        options: .regularExpression
                    ) != nil
                else { throw AppTerminalError("Association and AP payload receipts disagree") }
                let mac = #"^[0-9a-f]{2}(:[0-9a-f]{2}){5}$"#
                let net = secure ? "198.18.61." : "198.18.62."
                guard row.bssid.utf8.count == 17, row.station.utf8.count == 17,
                    row.bssid.range(of: mac, options: .regularExpression) != nil,
                    row.station.range(of: mac, options: .regularExpression) != nil,
                    row.dhcp.hasPrefix(net), let host = UInt8(row.dhcp.dropFirst(net.count)),
                    row.dhcp == net + String(host), row.nonce.peer == net + "1"
                else { throw AppTerminalError("Unexpected AP receipt addresses") }
            } else {
                try Self.validateProfiles(raw, step: action)
                proof = raw
            }
            try proof.write(
                to: URL(fileURLWithPath: dir).appendingPathComponent(
                    "wifi-" + action + "-" + UUID().uuidString + ".json"
                ),
                options: .withoutOverwriting
            )
        }

        private struct AP: Codable {
            struct Receiver: Codable { let challengeSHA256, peer, interface: String }
            struct Probe: Codable {
                let challengeSHA256, client, peer, interface: String
                let responseBytes: Int
            }
            let ssid, bssid, station, dhcp: String
            let secure: Bool
            let apReceipt: Receiver
            let nonce: Probe
        }
        static func validateProfiles(_ data: Data, step: String) throws {
            let row = try WendyFixtureJSON.object(data, requireUniqueKeys: true)
            func canonical(_ value: Any?) -> Bool {
                guard let text = value as? String, let id = UUID(uuidString: text) else {
                    return false
                }
                return id.uuidString.lowercased() == text
            }
            guard Set(row.keys) == ["wifiProfiles", "peer", "secured", "sentinelUUID"],
                row["wifiProfiles"] as? String == step, canonical(row["sentinelUUID"])
            else { throw AppTerminalError("Invalid saved profile receipt") }
            for role in ["secured", "peer"] {
                if role == "secured" && step == "rank-forgotten" {
                    guard row[role] is NSNull else {
                        throw AppTerminalError("Forgotten profile still present")
                    }
                } else {
                    guard let profile = row[role] as? [String: Any],
                        Set(profile.keys) == ["uuid", "priority"], canonical(profile["uuid"]),
                        let priority = profile["priority"] as? NSNumber,
                        CFGetTypeID(priority) != CFBooleanGetTypeID(),
                        ["s", "i", "l", "q", "S", "I", "L", "Q", "c", "C"].contains(
                            String(cString: priority.objCType)
                        )
                    else { throw AppTerminalError("Invalid saved profile values") }
                }
            }
        }

        func clean() async throws {
            func nm(_ args: [String]) async throws -> [String] {
                let result = try await cli.run(
                    executable: "/usr/local/bin/nmcli",
                    arguments: ["--wait", "10"] + args,
                    timeoutSeconds: 13,
                    recording: .privateCommand
                )
                guard result.status.isSuccess && !result.timedOut else {
                    throw AppTerminalError("Private Wi-Fi cleanup failed")
                }
                return result.stdout.split(whereSeparator: \.isNewline).map(String.init)
            }
            let active = try await nm(["-g", "GENERAL.CONNECTION", "device", "show", "wqclient"])
            if active.contains(secured) || active.contains(open) {
                _ = try await nm(["device", "disconnect", "wqclient"])
            }
            let saved = try await nm(["-g", "NAME", "connection", "show"])
            for ssid in [secured, open] where saved.contains(ssid) {
                _ = try await nm(["connection", "delete", "id", ssid])
            }
            try await observe("profiles-removed")
        }
    }
#endif
