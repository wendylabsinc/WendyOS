import ArgumentParser
import Foundation
import WendyE2ETesting

#if canImport(Darwin)
    import CoreFoundation
    import Darwin
#elseif canImport(Glibc)
    import CoreFoundation
    import Glibc
#endif

/// Runs on the CLI machine. The cache supplies routing hints, never identity.
struct DeviceCacheCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_device-cache",
        shouldDisplay: false
    )
    @Option var cli: String
    @Option var authConfig: String
    @Option var target: String
    @Option var fixture: String
    @Option var output: String

    mutating func run() async throws {
        do {
            try await prepare()
        } catch {
            // CLI stderr and parser diagnostics may include private fixture data.
            let reason =
                (error as? ValidationError)?.message
                ?? "Could not read, run or publish the dedicated fixture."
            FileHandle.standardError.write(
                Data("ERROR: device cache fixture preflight failed: \(reason)\n".utf8)
            )
            throw ExitCode.failure
        }
    }

    private func prepare() async throws {
        #if os(macOS) || os(Linux)
            let env = ProcessInfo.processInfo.environment
            guard env["WENDY_AGENT_SOCKET", default: ""].isEmpty else {
                throw ValidationError("Unset WENDY_AGENT_SOCKET for device cache preflight.")
            }
            let start = ContinuousClock.now
            let host = try Self.targetHost(target)
            let files = FileManager.default
            let seed = URL(fileURLWithPath: fixture)
            let snapshot = URL(fileURLWithPath: output)
            let source = URL(fileURLWithPath: authConfig)
            guard let homePath = env["HOME"], homePath.hasPrefix("/") else {
                throw ValidationError("A CLI host HOME is required.")
            }
            let home = URL(fileURLWithPath: homePath)
            let personal = home.appendingPathComponent(".wendy")
            let config = personal.appendingPathComponent("config.json")
            let inventory = personal.appendingPathComponent("devices.json")
            guard !Self.sameFile(source, config),
                ![config, inventory, source].contains(where: {
                    Self.sameFile(seed, $0) || Self.sameFile(snapshot, $0)
                }),
                !Self.sameFile(seed, snapshot)
            else {
                throw ValidationError(
                    "Use separate dedicated auth, fixture and snapshot files on the CLI machine."
                )
            }
            // Stage the validated object from this single read, never reopen the auth path.
            let profile = try Self.object(Data(contentsOf: source))
            let accounts = profile.filter { $0.key.lowercased() == "auth" }
            guard !Self.containsPersistentCredential(profile), accounts.count <= 1,
                accounts.values.allSatisfy({ ($0 as? [Any]).map { $0.count <= 1 } == true })
            else {
                throw ValidationError(
                    "Supply a dedicated single-account fixture without refresh or registry credentials."
                )
            }
            guard profile.keys.filter({ $0.lowercased() == "devicepins" }) == ["devicePins"],
                let pins = profile["devicePins"] as? [String: [String: Any]], let pin = pins[host],
                pin.keys.filter({ $0.lowercased() == "principal" }) == ["principal"],
                let principal = pin["principal"] as? String, !principal.isEmpty
            else {
                throw ValidationError(
                    "The auth fixture requires an existing saved device principal for the explicit target."
                )
            }
            var initial: Data?
            if files.fileExists(atPath: seed.path) {
                let prepared = try Self.object(Data(contentsOf: seed))
                guard prepared["e2eTarget"] as? String == target,
                    (prepared["devices"] as? [Any])?.count == 1
                else {
                    throw ValidationError(
                        "The prepared fixture must contain only the selected target."
                    )
                }
                initial = try JSONSerialization.data(
                    withJSONObject: Self.cache(prepared, host: host)
                )
            }
            let temp = files.temporaryDirectory.appendingPathComponent(
                "wendy-e2e-cache-preflight-" + UUID().uuidString
            )
            try files.createDirectory(
                at: temp,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let directory = temp.appendingPathComponent(".wendy")
            let info: String
            let refreshed: [String: Any]
            do {
                try files.createDirectory(
                    at: directory,
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
                try Self.publish(
                    try JSONSerialization.data(withJSONObject: profile),
                    to: directory.appendingPathComponent("config.json")
                )
                if let initial {
                    try Self.publish(initial, to: directory.appendingPathComponent("devices.json"))
                }
                let session = try await WendyE2ESession.begin(
                    for: .current,
                    env: [
                        "HOME": temp.path, "WENDY_CONFIG_DIR": directory.path,
                        "WENDY_ANALYTICS": "false",
                    ]
                )
                let result = try await session.run(
                    executable: cli,
                    arguments: ["--json", "--device", target, "device", "info", "--read-only"],
                    timeoutSeconds: 30,
                    recording: .privateCommand
                )
                if result.timedOut {
                    throw ValidationError("Device cache preflight timed out after 30 seconds.")
                }
                guard result.status.isSuccess else {
                    throw ValidationError(
                        "The CLI refused device cache preflight (\(result.status))."
                    )
                }
                _ = try Self.object(Data(result.stdout.utf8))
                info = result.stdout
                refreshed = try Self.cache(
                    Self.object(Data(contentsOf: directory.appendingPathComponent("devices.json"))),
                    host: host
                )
            } catch {
                try files.removeItem(at: temp)
                throw error
            }
            try files.removeItem(at: temp)
            try Self.publish(try JSONSerialization.data(withJSONObject: refreshed), to: snapshot)
            if initial == nil {
                var prepared = refreshed
                prepared["e2eTarget"] = target
                try Self.publish(
                    try JSONSerialization.data(withJSONObject: prepared),
                    to: seed,
                    exclusive: true
                )
            }
            print(info, terminator: "")
            let mode = initial == nil ? "cold" : "seeded"
            FileHandle.standardError.write(
                Data("==> Device cache preflight (\(mode)): \(start.duration(to:.now))\n".utf8)
            )
        #else
            throw ValidationError("The Bash device cache preflight requires a POSIX CLI machine.")
        #endif
    }

    #if os(macOS) || os(Linux)
        // Match the dedicated read-only fixture contract, including nested credential fields.
        private static func containsPersistentCredential(_ value: Any) -> Bool {
            if let object = value as? [String: Any] {
                return object.contains { key, child in
                    ["refreshtoken", "registryprivatekey", "registrykeyid"].contains(
                        key.lowercased()
                    )
                        || containsPersistentCredential(child)
                }
            }
            return (value as? [Any])?.contains(where: containsPersistentCredential) ?? false
        }

        private static func sameFile(_ lhs: URL, _ rhs: URL) -> Bool {
            if lhs.standardizedFileURL.resolvingSymlinksInPath().path
                == rhs.standardizedFileURL.resolvingSymlinksInPath().path
            {
                return true
            }
            var a = stat()
            var b = stat()
            return stat(lhs.path, &a) == 0 && stat(rhs.path, &b) == 0 && a.st_dev == b.st_dev
                && a.st_ino == b.st_ino
        }

        private static func normalized(_ value: String) -> String {
            var host = value.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            if host.hasSuffix(".") { host.removeLast() }
            if host.hasSuffix(".local") { host.removeLast(6) }
            return host
        }

        private static func targetHost(_ target: String) throws -> String {
            // The product selects a LAN pin by the literal host, not a percent-decoded URL
            // authority. Preserve the IPv6 scope and remove only an actual port.
            let value = target.trimmingCharacters(in: .whitespacesAndNewlines)
            let invalid = ValidationError("Invalid explicit device hostname.")
            guard !value.isEmpty,
                !value.contains(where: { "/?#@".contains($0) || $0.isWhitespace || $0.isNewline })
            else { throw invalid }
            var host = value[...]
            var port: Substring?
            if value.hasPrefix("[") {
                guard let close = value.firstIndex(of: "]") else { throw invalid }
                host = value[value.index(after: value.startIndex)..<close]
                let tail = value[value.index(after: close)...]
                guard tail.first == ":" else { throw invalid }
                port = tail.dropFirst()
            } else if let colon = value.firstIndex(of: ":"), colon == value.lastIndex(of: ":") {
                host = value[..<colon]
                port = value[value.index(after: colon)...]
            }
            if let port {
                guard !port.isEmpty, port.utf8.allSatisfy({ (48...57).contains($0) }),
                    UInt16(port).map({ $0 > 0 }) == true
                else { throw invalid }
            }
            if host.contains(":") {
                var ip = in6_addr()
                guard inet_pton(AF_INET6, String(host.prefix { $0 != "%" }), &ip) == 1 else {
                    throw invalid
                }
            } else if host.contains("%") || value.hasPrefix("[") {
                throw invalid
            }
            let key = normalized(String(host))
            guard !key.isEmpty else { throw invalid }
            return key
        }

        private static func object(_ bytes: Data) throws -> [String: Any] {
            let invalid = ValidationError("Expected a UTF-8 JSON object in device cache preflight.")
            guard String(validating: bytes, as: UTF8.self) != nil, !bytes.contains(0),
                !bytes.starts(with: [0xef, 0xbb, 0xbf])
            else { throw invalid }
            // Foundation accepts trailing commas. The CLI writes strict JSON.
            var quoted = false
            var escaped = false
            var previous: UInt8?
            for byte in bytes {
                if quoted {
                    if escaped {
                        escaped = false
                    } else if byte == UInt8(ascii: "\\") {
                        escaped = true
                    } else if byte == UInt8(ascii: "\"") {
                        quoted = false
                    }
                } else {
                    switch byte {
                    case 0x09, 0x0A, 0x0D, 0x20: continue
                    case UInt8(ascii: "\""): quoted = true
                    case UInt8(ascii: "]"), UInt8(ascii: "}"):
                        if previous == UInt8(ascii: ",") { throw invalid }
                    default: break
                    }
                    previous = byte
                }
            }
            guard let object = (try? JSONSerialization.jsonObject(with: bytes)) as? [String: Any]
            else {
                throw ValidationError("Expected a JSON object in device cache preflight.")
            }
            return object
        }

        private static func integer(_ value: Any?) -> Int? {
            guard let number = value as? NSNumber,
                CFGetTypeID(number) != CFBooleanGetTypeID(),
                !["d", "f"].contains(String(cString: number.objCType))
            else { return nil }
            return Int(number.stringValue)
        }

        private static func cache(_ document: [String: Any], host: String) throws -> [String: Any] {
            guard integer(document["version"]) == 1,
                let devices = document["devices"] as? [[String: Any]]
            else {
                throw ValidationError("Unsupported device cache document.")
            }
            let matches = devices.filter { ($0["hostname"] as? String).map(normalized) == host }
            guard matches.count == 1, let entry = matches.first, let ip = entry["ip"] as? String,
                let port = integer(entry["port"]), (1...65535).contains(port)
            else { throw ValidationError("Invalid or ambiguous target address hint.") }
            let address = String(ip.prefix { $0 != "%" })
            var ipv4 = in_addr()
            var ipv6 = in6_addr()
            guard !ip.utf8.contains(0),
                inet_pton(AF_INET, address, &ipv4) == 1 || inet_pton(AF_INET6, address, &ipv6) == 1
            else {
                throw ValidationError("Invalid cached IP address.")
            }
            // discoverycache.Entry's public fields. A seed cannot smuggle an unrelated config object into the snapshot.
            let strings = [
                "id", "displayName", "hostname", "ip", "meshName", "interfaceName", "agentVersion",
                "deviceType", "os", "osVersion", "cpuArchitecture", "lastSeen",
            ]
            var route: [String: Any] = ["port": port]
            for key in strings { route[key] = entry[key] as? String }
            for key in ["assetId", "orgId"] { route[key] = integer(entry[key]) }
            route["wiredAddresses"] = entry["wiredAddresses"] as? [String]
            if let mtls = entry["mtls"] as? NSNumber, CFGetTypeID(mtls) == CFBooleanGetTypeID() {
                route["mtls"] = mtls.boolValue
            }
            return ["version": 1, "devices": [route]]
        }

        /// The same-directory inode is complete and private before it acquires a visible name.
        private static func publish(
            _ bytes: Data,
            to destination: URL,
            exclusive: Bool = false
        ) throws {
            let parent = destination.deletingLastPathComponent()
            if !FileManager.default.fileExists(atPath: parent.path) {
                try FileManager.default.createDirectory(
                    at: parent,
                    withIntermediateDirectories: true,
                    attributes: [.posixPermissions: 0o700]
                )
            }
            var template = Array(
                parent.appendingPathComponent(".wendy-cache-XXXXXX").path.utf8CString
            )
            let fd = mkstemp(&template)
            guard fd >= 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
            let temp = template.withUnsafeBufferPointer { String(cString: $0.baseAddress!) }
            defer { _ = unlink(temp) }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            try handle.write(contentsOf: bytes)
            try handle.close()
            let status = exclusive ? link(temp, destination.path) : rename(temp, destination.path)
            if status != 0 {
                if exclusive && errno == EEXIST {
                    throw ValidationError("Fixture appeared during preparation; retry the run.")
                }
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
        }
    #endif
}
