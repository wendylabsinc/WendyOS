#if os(Linux)
    import Foundation
    import FoundationXML
    import Glibc
    import Testing
    import WendyE2ETesting

    /// Auth's provisioned paired scopes. The stock Swift process inherits the Agent
    /// mount/network scope; Agent exec is direct, not a namespace-prefix launcher.
    struct AuthModesLANFixture: Sendable {
        struct Scope: Decodable, Sendable {
            let disposable: Bool
            let agentIP, clientIP: String
            let agentMountNamespace, agentNetworkNamespace, clientNetworkNamespace,
                clientMountNamespace: String
            let outerMountNamespace, outerNetworkNamespace: String
            let clientPrefix: [String]
            let avahiBrowse, avahiLibraryPath, clientBus, nativeInstance: String

            func requireAgent() throws {
                try #require(disposable && geteuid() != 0)
                for (kind, expected, outer) in [
                    ("mnt", agentMountNamespace, outerMountNamespace),
                    ("net", agentNetworkNamespace, outerNetworkNamespace),
                ] {
                    let actual = try FileManager.default.destinationOfSymbolicLink(
                        atPath: "/proc/self/ns/" + kind
                    )
                    try #require(actual == expected)
                    try #require(
                        AuthModesSeedFixture.privateNamespace(kind, current: actual, outer: outer)
                    )
                }
                try #require(
                    AuthModesSeedFixture.privateNamespace(
                        "net",
                        current: clientNetworkNamespace,
                        outer: agentNetworkNamespace
                    )
                )
            }
        }

        struct Advertisement: Equatable, Sendable {
            let port: Int
            let txt: [String: String]
        }
        let scope: Scope
        let artifacts: URL
        let initialAdvertisement: Advertisement
        private let avahi = URL(fileURLWithPath: "/etc/avahi/services/wendy-agent.service")
        private let avahiDevice, avahiInode: UInt64

        init(artifacts: URL) throws {
            let value = ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_LAN_FIXTURE"]
            let path = try #require(value)
            scope = try JSONDecoder().decode(
                Scope.self,
                from: Data(contentsOf: URL(fileURLWithPath: path))
            )
            self.artifacts = artifacts
            try scope.requireAgent()
            try #require(scope.agentIP == "192.0.2.1" && scope.clientIP == "192.0.2.2")
            try #require(!scope.clientPrefix.isEmpty && scope.clientPrefix[0].hasPrefix("/"))
            for path in ["/var/lib/wendy", "/run/wendy-agent", "/etc/avahi/services"] {
                let attrs = try FileManager.default.attributesOfItem(atPath: path)
                try #require(attrs[.type] as? FileAttributeType == .typeDirectory)
                try #require((attrs[.ownerAccountID] as? NSNumber)?.uint32Value == geteuid())
                let expectedMode = path == "/etc/avahi/services" ? 0o755 : 0o700
                try #require((attrs[.posixPermissions] as? NSNumber)?.intValue == expectedMode)
                try #require(FileManager.default.contentsOfDirectory(atPath: path).isEmpty)
            }
            let mountInfo = try String(contentsOfFile: "/proc/self/mountinfo", encoding: .utf8)
            for path in ["/var/lib/wendy", "/run/wendy-agent", "/etc/avahi"] {
                let matching = mountInfo.split(whereSeparator: \.isNewline).filter { line in
                    let parts = line.components(separatedBy: " - ")
                    guard parts.count == 2 else { return false }
                    let fields = parts[0].split(whereSeparator: \.isWhitespace)
                    guard fields.count >= 6, fields[4] == Substring(path),
                        parts[1].hasPrefix("tmpfs ")
                    else { return false }
                    return Set(fields[5].split(separator: ",")).isSuperset(of: [
                        "nodev", "nosuid", "noexec",
                    ])
                }
                try #require(matching.count == 1)
                try #require(!FileManager.default.fileExists(atPath: path + "/auth-a20-outer"))
            }
            let template = try Data(
                contentsOf: URL(
                    fileURLWithPath: AuthModesFixture.root
                        + "/packaging/linux/avahi/wendy-agent.service"
                )
            )
            let original = try Self.parseXML(template)
            initialAdvertisement = original
            try #require(original.txt["access"] == nil && original.txt["tls"] == nil)
            let createdPath = avahi
            try template.write(to: createdPath, options: .withoutOverwriting)
            var complete = false
            defer {
                if !complete {
                    do { try FileManager.default.removeItem(at: createdPath) } catch {
                        Issue.record(error, "Partial template setup cleanup failed")
                    }
                }
            }
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o644],
                ofItemAtPath: avahi.path
            )
            let attrs = try FileManager.default.attributesOfItem(atPath: avahi.path)
            avahiDevice = try #require((attrs[.systemNumber] as? NSNumber)?.uint64Value)
            avahiInode = try #require((attrs[.systemFileNumber] as? NSNumber)?.uint64Value)
            complete = true
        }

        func verifyClient(_ cli: WendyE2ESession) async throws {
            let uid = try await tool(
                cli,
                prefix: scope.clientPrefix,
                arguments: ["/usr/bin/id", "-u"]
            )
            let net = try await tool(
                cli,
                prefix: scope.clientPrefix,
                arguments: ["/usr/bin/readlink", "/proc/self/ns/net"]
            )
            let mount = try await tool(
                cli,
                prefix: scope.clientPrefix,
                arguments: ["/usr/bin/readlink", "/proc/self/ns/mnt"]
            )
            let expectedUID = String(geteuid()) + "\n"
            try #require(String(decoding: uid, as: UTF8.self) == expectedUID)
            try #require(
                String(decoding: net, as: UTF8.self) == scope.clientNetworkNamespace + "\n"
            )
            try #require(
                String(decoding: mount, as: UTF8.self) == scope.clientMountNamespace + "\n"
            )
        }

        private func tool(
            _ cli: WendyE2ESession,
            prefix: [String] = [],
            arguments: [String],
            timeoutSeconds: Int = 12
        ) async throws -> Data {
            let result = try await cli.run(
                executable: prefix.first ?? arguments[0],
                arguments: prefix.isEmpty
                    ? Array(arguments.dropFirst()) : Array(prefix.dropFirst()) + arguments,
                environment: [
                    "PATH": ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin"
                ],
                timeoutSeconds: timeoutSeconds,
                recording: .privateCommand
            )
            try AuthModesDirectCLI.requirePublic(Data(result.stdout.utf8), Data(result.stderr.utf8))
            guard !result.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
            try result.requireSuccess()
            try #require(result.stderr.isEmpty)
            return Data(result.stdout.utf8)
        }

        func advertisement() throws -> Advertisement {
            try scope.requireAgent()
            return try Self.parseXML(Data(contentsOf: avahi))
        }

        func marker() throws -> Int32? {
            let path = "/run/wendy-agent/remote-seen.lan"
            guard FileManager.default.fileExists(atPath: path) else { return nil }
            return Int32(
                try String(contentsOfFile: path, encoding: .utf8).trimmingCharacters(
                    in: .whitespacesAndNewlines
                )
            )
        }

        func resolve(
            _ cli: WendyE2ESession,
            timeoutSeconds: Int = 12
        ) async throws -> AuthModesDiscovery.AvahiService {
            let bytes = try await tool(
                cli,
                prefix: scope.clientPrefix,
                arguments: [
                    "/usr/bin/env", "LD_LIBRARY_PATH=" + scope.avahiLibraryPath,
                    "DBUS_SYSTEM_BUS_ADDRESS=" + scope.clientBus, scope.avahiBrowse, "-prtk",
                    "_wendyos._udp",
                ],
                timeoutSeconds: timeoutSeconds
            )
            return try AuthModesDiscovery.avahiService(
                String(decoding: bytes, as: UTF8.self),
                instance: scope.nativeInstance,
                interface: "client0",
                address: scope.agentIP
            )
        }

        static func displayName(_ service: AuthModesDiscovery.AvahiService) -> String {
            let name = service.txt["displayname"] ?? String(service.host.dropLast(".local".count))
            return name.isEmpty ? service.instance : name
        }

        struct DiscoveryRow: Decodable, Sendable {
            let displayName, hostname, ipAddress: String
            let port: Int
            let access: String?
            let isMTLS: Bool?
        }

        /// Empty exact-target scans alone may retry. Any returned wrong or
        /// duplicate row, unrelated stderr or command failure remains red.
        func discover(
            _ computer: AuthModesComputer,
            matching service: AuthModesDiscovery.AvahiService
        ) async throws -> (row: DiscoveryRow, attempts: Int) {
            struct Discovery: Decodable { let lanDevices: [DiscoveryRow] }
            for attempt in 0..<3 {
                let output = try await computer.run(
                    ["discover", "--type", "lan", "--timeout", "5s"],
                    device: false
                )
                try output.result.requireSuccess()
                try #require(output.stderr.isEmpty)
                _ = try AuthModesJSON.object(output.stdout)
                let rows = try JSONDecoder().decode(Discovery.self, from: output.stdoutBytes)
                    .lanDevices
                if rows.isEmpty && attempt < 2 { continue }
                try #require(rows.count == 1)
                let row = rows[0]
                try #require(row.displayName == Self.displayName(service))
                try #require(row.hostname == service.host && row.ipAddress == service.address)
                try #require(row.port == service.port)
                return (row, attempt + 1)
            }
            throw AuthModesDiscovery.Failure.missingOrDuplicatedTarget
        }

        func cleanup(pids: [Int32]) throws {
            try scope.requireAgent()
            for pid in pids {
                try #require(!FileManager.default.fileExists(atPath: "/proc/\(pid)"))
            }
            let chunk = URL(fileURLWithPath: "/var/lib/wendy/chunk-index.db")
            if FileManager.default.fileExists(atPath: chunk.path) {
                // Init proved an empty private mount. Only this fixture's real
                // Agent may have created its normal index; never remove a live DB.
                try #require(!pids.isEmpty)
                for pid in pids {
                    try #require(!FileManager.default.fileExists(atPath: "/proc/\(pid)"))
                }
                let attrs = try FileManager.default.attributesOfItem(atPath: chunk.path)
                try #require(attrs[.type] as? FileAttributeType == .typeRegular)
                try #require((attrs[.ownerAccountID] as? NSNumber)?.uint32Value == geteuid())
                try FileManager.default.removeItem(at: chunk)
            }
            for name in ["remote-seen.lan", "cloud-enrolled"] {
                let path = URL(fileURLWithPath: "/run/wendy-agent/" + name)
                if FileManager.default.fileExists(atPath: path.path) {
                    let contents = try String(contentsOf: path, encoding: .utf8).trimmingCharacters(
                        in: .whitespacesAndNewlines
                    )
                    try #require(pids.contains(Int32(contents) ?? -1))
                    try FileManager.default.removeItem(at: path)
                }
            }
            for path in [
                "/var/lib/wendy/agent-control/agent.sock",
                "/var/lib/wendy/sensor-read/sensors.sock",
            ] {
                if FileManager.default.fileExists(atPath: path) {
                    let attrs = try FileManager.default.attributesOfItem(atPath: path)
                    try #require(attrs[.type] as? FileAttributeType == .typeSocket)
                    try FileManager.default.removeItem(atPath: path)
                }
            }
            for path in ["/var/lib/wendy/agent-control", "/var/lib/wendy/sensor-read"] {
                if FileManager.default.fileExists(atPath: path) {
                    let attributes = try FileManager.default.attributesOfItem(atPath: path)
                    try #require(attributes[.type] as? FileAttributeType == .typeDirectory)
                    try #require(
                        (attributes[.ownerAccountID] as? NSNumber)?.uint32Value == geteuid()
                    )
                    try #require(FileManager.default.contentsOfDirectory(atPath: path).isEmpty)
                    try FileManager.default.removeItem(atPath: path)
                }
            }
            let attrs = try FileManager.default.attributesOfItem(atPath: avahi.path)
            try #require((attrs[.systemNumber] as? NSNumber)?.uint64Value == avahiDevice)
            try #require((attrs[.systemFileNumber] as? NSNumber)?.uint64Value == avahiInode)
            try FileManager.default.removeItem(at: avahi)
            let emptyPaths = ["/var/lib/wendy", "/run/wendy-agent", "/etc/avahi/services"]
            for path in emptyPaths {
                try #require(FileManager.default.contentsOfDirectory(atPath: path).isEmpty)
            }
            try JSONSerialization.data(
                withJSONObject: [
                    "AgentPIDs": pids, "allAgentsGone": true,
                    "ownedTemplateRemoved": true, "emptyPrivatePaths": emptyPaths,
                ],
                options: [.sortedKeys]
            ).write(
                to: artifacts.appendingPathComponent(
                    "auth-modes-lan-cleanup-" + UUID().uuidString + ".json"
                )
            )
        }

        private static func parseXML(_ bytes: Data) throws -> Advertisement {
            final class Delegate: NSObject, XMLParserDelegate {
                var values: [Advertisement] = [], port = "", type = "", txt: [String: String] = [:],
                    text = "", invalid = false
                func parser(
                    _ p: XMLParser,
                    didStartElement name: String,
                    namespaceURI: String?,
                    qualifiedName: String?,
                    attributes: [String: String]
                ) {
                    text = ""
                    if name == "service" {
                        port = ""
                        type = ""
                        txt = [:]
                    }
                }
                func parser(_ p: XMLParser, foundCharacters string: String) { text += string }
                func parser(
                    _ p: XMLParser,
                    didEndElement name: String,
                    namespaceURI: String?,
                    qualifiedName: String?
                ) {
                    let value = text.trimmingCharacters(in: .whitespacesAndNewlines)
                    if name == "type" { type = value }
                    if name == "port" { port = value }
                    if name == "txt-record" {
                        let pair = value.split(
                            separator: "=",
                            maxSplits: 1,
                            omittingEmptySubsequences: false
                        )
                        if pair.count == 2 {
                            if txt[String(pair[0])] != nil { invalid = true }
                            txt[String(pair[0])] = String(pair[1])
                        }
                    }
                    if name == "service", type == "_wendyos._udp" {
                        values.append(Advertisement(port: Int(port) ?? -1, txt: txt))
                    }
                    text = ""
                }
            }
            let delegate = Delegate()
            let parser = XMLParser(data: bytes)
            parser.shouldResolveExternalEntities = false
            parser.delegate = delegate
            try #require(parser.parse() && !delegate.invalid && delegate.values.count == 1)
            return delegate.values[0]
        }
    }
#endif
