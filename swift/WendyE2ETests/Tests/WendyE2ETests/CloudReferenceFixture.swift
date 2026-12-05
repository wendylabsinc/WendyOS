import Foundation
import Testing
import WendyE2ETesting

// Live tests require deliberate opt-in and an isolated, single-tenant auth file.
// Never copy a shared HOME, mint credentials, or use a LAN address as a Cloud ID.
enum CloudReferenceFixture {
    static let enabled = ProcessInfo.processInfo.environment["WENDY_E2E_CLOUD_READ_ONLY"] == "true"

    static let lanEnabled = ProcessInfo.processInfo.environment["WENDY_E2E_LAN_READ_ONLY"] == "true"

    static let brokerOnly =
        ProcessInfo.processInfo.environment["WENDY_E2E_CLOUD_BROKER_ONLY"] == "true"
    static let brokerHostSupported =
        !brokerOnly
        || (WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .macOS
            && WendyE2EMachineOS.current == .macOS)
    static let brokerPorts = [50051, 50052, 50053]
    static let brokerProfile: String = {
        let destinations = brokerPorts.map { #"(remote tcp "*:\#($0)")"# }.joined(separator: " ")
        return "(version 1)(allow default)(deny network-outbound \(destinations))"
    }()
    static let brokerLauncher: String = {
        "/usr/bin/sandbox-exec -p " + LocalCLIAssertions.quote(brokerProfile)
    }()

    struct Target: Sendable {
        let endpoint: String
        let tenant: String
        let asset: String
        let name: String
        let pkiName: String
        let deviceType: String
        let os: String
        let architecture: String

        var principal: String { "spiffe://wendy.sh/tenant/\(tenant)/device/\(pkiName)" }
        var selector: String { "cloud://\(endpoint)/tenant/\(tenant)/asset/\(asset)" }
        var flags: [String] { ["--cloud-grpc", endpoint, "--device", asset, "--json"] }
    }

    static func target() throws -> Target {
        func value(_ suffix: String) throws -> String {
            let key = "WENDY_E2E_CLOUD_" + suffix
            return try #require(
                ProcessInfo.processInfo.environment[key],
                "Set \(key) for the owned Cloud fixture"
            )
        }
        let target = try Target(
            endpoint: value("ENDPOINT"),
            tenant: value("TENANT_UUID"),
            asset: value("ASSET_ID"),
            name: value("DEVICE_NAME"),
            pkiName: value("PKI_DEVICE_NAME"),
            deviceType: value("DEVICE_TYPE"),
            os: value("OS"),
            architecture: value("CPU_ARCHITECTURE")
        )
        try #require(UUID(uuidString: target.tenant) != nil)
        try #require(UUID(uuidString: target.asset) != nil)
        try #require(!target.name.isEmpty && !target.pkiName.isEmpty)
        try #require(
            !target.deviceType.isEmpty && !target.os.isEmpty && !target.architecture.isEmpty
        )
        return target
    }

    static func prepareLANObserver(
        _ observer: WendyE2ESession,
        target: Target,
        brokerOnly: Bool
    ) async throws {
        let address = try HTTPAppFixture.requireLANDevice(WendyE2EEnvironment.deviceAddress)
        try await prepare(observer, target: target)
        try await requireLANBinding(observer, address: address, target: target)
        let rows = try await roster(observer, target: target, all: false)
        try selected(rows, target: target)
        guard brokerOnly else { return }
        try #require(target.endpoint.hasSuffix(":443"), "The broker fixture requires port 443")
        let hint = try #require(
            rows.first { $0["id"] as? String == target.asset }?["address"] as? String
        )
        try #require(hint.isEmpty || hint == address, "Unsupported Cloud roster LAN address")
        let probe = try HTTPAppFixture.tcpProbePath(observer)
        for port in brokerPorts {
            let result = try await observer.run(
                executable: "/usr/bin/sandbox-exec",
                arguments: [
                    "-p", brokerProfile, probe, "http-app-tcp-probe", "denied",
                    "127.0.0.1", String(port),
                ],
                timeoutSeconds: 30,
                requireUTF8: true
            )
            guard result.status.isSuccess else {
                throw AppTerminalError(
                    "Broker-only TCP denial probe \(result.status): \(result.stderr)"
                )
            }
        }
        // Read only the bounded DNS-SD snapshot; keep service identities private
        // in the recorder and never connect to another device.
        let snapshot = try await observer.run(
            executable: "/usr/bin/dns-sd",
            arguments: ["-Z", "_wendyos._udp", "local."],
            timeoutSeconds: 4,
            requireUTF8: true,
            recording: .privateCommand
        )
        try #require(!snapshot.timedOut, "DNS-SD browser ended before the snapshot completed")
        try requireBonjourSnapshot(
            snapshot.stdout,
            target: target,
            allowedPorts: Set(brokerPorts)
        )
    }

    static func scenario() throws -> CLIAndAgentScenario {
        try #require(
            WendyE2EEnvironment.isolation == .perTest,
            "Live credentials require per-test isolation"
        )
        return CLIAndAgentScenario(after: { cli, _ in try await cleanUp(cli) })
    }

    static func cleanUp(_ cli: WendyE2ESession) async throws {
        try await cli.sh(
            posix: "rm -rf \"$HOME/.wendy\" && rm -f .cloud-reference-before.json",
            power:
                "if (Test-Path '../.wendy') { Remove-Item -Recurse -Force '../.wendy' -ErrorAction Stop }; if (Test-Path '.cloud-reference-before.json') { Remove-Item -Force '.cloud-reference-before.json' -ErrorAction Stop }"
        )
    }

    static func prepare(
        _ cli: WendyE2ESession,
        target: Target,
        selectableAs context: String? = nil
    ) async throws {
        let home = try #require(cli.env["HOME"], "Live Cloud specs require an isolated HOME")
        try #require(cli.workingDirectory == home + (home.contains("\\") ? "\\work" : "/work"))
        // Read credentials only within the CLI sandbox, never through a recorded
        // shell result. The snapshot stays beside the isolated work directory.
        let script = """
            import datetime, json, os, pathlib, sys
            os.umask(0o077)
            endpoint, tenant, context = sys.argv[1:]
            path = pathlib.Path(os.environ['HOME']) / '.wendy/config.json'
            config = json.loads(path.read_text())
            entries = config.get('auth', [])
            assert len(entries) == 1, 'use a single-tenant auth fixture'
            auth = entries[0]
            assert auth['cloudGRPC'] == endpoint, 'fixture endpoint mismatch'
            principal = auth['certificates'][0]['principalUri']
            assert principal.startswith('spiffe://wendy.sh/tenant/' + tenant + '/operator/'), 'fixture tenant mismatch'
            expiry_text = auth.get('oauthExpiresAt')
            assert expiry_text, 'read-only fixture needs oauthExpiresAt freshness metadata before any CLI call'
            expiry = datetime.datetime.fromisoformat(expiry_text.replace('Z', '+00:00'))
            remaining = (expiry - datetime.datetime.now(datetime.timezone.utc)).total_seconds()
            assert remaining > 300, 'read-only fixture needs an access token valid for at least five more minutes; obtain a new Dev sign-in, never refresh a copied rotating token'
            config['defaultDevice'] = 'unrelated-default.invalid'
            if context:
                # Put the unrelated entry first so an implicit first-entry selection fails.
                auth['name'] = context
                config['auth'].insert(0, {'name': 'other', 'cloudGRPC': '127.0.0.1:1', 'cloudDashboard': ''})
                config['currentContext'] = context
            pathlib.Path('.cloud-reference-before.json').write_text(json.dumps(config))
            if context:
                config['currentContext'] = 'other'
            path.write_text(json.dumps(config))
            """
        try await python(cli, script, [target.endpoint, target.tenant, context ?? ""])
    }

    static func requireLANBinding(
        _ cli: WendyE2ESession,
        address: String,
        target: Target
    ) async throws {
        // Trust comes from the fixture’s existing binding, independently of the LAN advertisement.
        try await python(
            cli,
            """
            import json, pathlib, sys
            address, principal = sys.argv[1:]
            original = json.loads(pathlib.Path('.cloud-reference-before.json').read_bytes())
            pin = original.get('devicePins', {}).get(address, {})
            assert pin.get('principal') == principal, 'LAN address needs its existing enrolled device binding'
            """,
            [address, target.principal]
        )
    }

    static func preserved(_ cli: WendyE2ESession) async throws {
        // Cloud discovery may learn pins in this disposable HOME. It must not
        // change credentials, current context, default tenant or settings. A normal
        // config save may remove the obsolete defaultDevice key.
        try await python(
            cli,
            """
            import json, os, pathlib
            before = json.loads(pathlib.Path('.cloud-reference-before.json').read_text())
            after = json.loads((pathlib.Path(os.environ['HOME']) / '.wendy/config.json').read_text())
            old_default = before.pop('defaultDevice', None)
            new_default = after.pop('defaultDevice', None)
            assert new_default in (None, old_default), 'legacy default was replaced'
            old_pins = before.pop('devicePins', {})
            new_pins = after.pop('devicePins', {})
            assert all(new_pins.get(key) == value for key, value in old_pins.items()), 'existing trust pins changed'
            assert before == after, 'credentials or target settings changed'
            """,
            []
        )
    }

    private static func python(
        _ cli: WendyE2ESession,
        _ script: String,
        _ args: [String]
    ) async throws {
        try await cli.sh(
            posix: "python3 -I -c \(LocalCLIAssertions.quote(script)) "
                + args.map(LocalCLIAssertions.quote).joined(separator: " "),
            power: "python -I -c \(LocalCLIAssertions.powerQuote(script)) "
                + args.map(LocalCLIAssertions.powerQuote).joined(separator: " ")
                + "; if ($LASTEXITCODE -ne 0) { throw 'Cloud fixture check failed' }"
        )
    }

    static func roster(
        _ cli: WendyE2ESession,
        target: Target,
        all: Bool,
        useCurrentContext: Bool = false
    ) async throws -> [[String: Any]] {
        let args =
            ["cloud", "discover", "--json"]
            + (useCurrentContext ? [] : ["--cloud-grpc", target.endpoint])
            + (all ? ["--all"] : [])
        let result = try await LocalCLIAssertions.run(cli, args, exit: 0)
        #expect(
            result.stderr.isEmpty
                || result.stderr
                    == "The saved default device is ignored; use --device <device> or set WENDY_DEVICE for this shell.\n"
        )
        let rows = try #require(
            try JSONSerialization.jsonObject(with: Data(result.stdout.utf8)) as? [[String: Any]]
        )
        var ids = Set<String>()
        for row in rows {
            let id = try #require(row["id"] as? String)
            #expect(UUID(uuidString: id) != nil)
            #expect(ids.insert(id).inserted)
            #expect(row["name"] is String)
            #expect(row["type"] is String)
            #expect(row["address"] is String)
            #expect(
                row["selector"] as? String
                    == "cloud://\(target.endpoint)/tenant/\(target.tenant)/asset/\(id)"
            )
        }
        return rows
    }

    static func selected(_ rows: [[String: Any]], target: Target) throws {
        let matches = rows.filter { $0["id"] as? String == target.asset }
        try #require(matches.count == 1, "the explicit Cloud fixture asset must be present")
        let row = try #require(matches.first)
        try #require(row["name"] as? String == target.name)
        try #require(row["pkiDeviceName"] as? String == target.pkiName)
        try #require(row["selector"] as? String == target.selector)
    }

    // Fixture expectations are independent of discovery rows and sibling CLI
    // responses. JSON has no unique peer ID; these are metadata assertions,
    // not an independent proof of the identity enforced by the mTLS transport.
    static func info(_ result: WendyE2EShellResult, target: Target) throws -> [String: Any] {
        let info = try #require(
            try JSONSerialization.jsonObject(with: Data(result.stdout.utf8)) as? [String: Any]
        )
        for field in ["version", "osVersion", "cliVersion"] {
            let value = try #require(info[field] as? String)
            #expect(!value.isEmpty)
        }
        #expect(info["deviceType"] as? String == target.deviceType)
        #expect(info["os"] as? String == target.os)
        #expect(info["cpuArchitecture"] as? String == target.architecture)
        _ = try JSONDecoder().decode(DeviceInfoHardwareFlags.self, from: Data(result.stdout.utf8))
        let org = try #require(info["organization"] as? [String: Any])
        #expect(org["id"] as? String == target.tenant)
        return info
    }

    static func brokerReadSucceeded(success: Bool, stderr: String, deviceName: String) -> Bool {
        success && stderr == "Connecting to \(deviceName) via cloud tunnel...\n"
    }

    static func requireBonjourSnapshot(
        _ output: String,
        target: Target,
        allowedPorts: Set<Int>
    ) throws {
        var services: [String: Set<Int>] = [:]
        var matches = Set<String>()
        var principals = Set<String>()

        for line in output.split(whereSeparator: \.isNewline) {
            let row = line.split(maxSplits: 2, whereSeparator: \.isWhitespace)
            guard row.count == 3 else { continue }
            let service = String(row[0])
            let kind = row[1]
            let value = String(row[2])

            if kind == "SRV" {
                let fields = value.split(whereSeparator: \.isWhitespace)
                guard fields.count >= 4, let port = Int(fields[2]) else {
                    throw AppTerminalError("Malformed DNS-SD SRV record")
                }
                services[service, default: []].insert(port)
                let host = String(fields[3])
                let pkiHost = host.hasSuffix(".local.") ? String(host.dropLast(7)) : host
                if pkiHost == target.pkiName { matches.insert(service) }
            } else if kind == "TXT" {
                let fields = try txtWords(value)
                var values: [String: String] = [:]
                for field in fields {
                    guard let equals = field.firstIndex(of: "=") else { continue }
                    values[String(field[..<equals])] = String(field[field.index(after: equals)...])
                }
                if values["principal"] == target.principal { principals.insert(service) }
                if values["id"] == target.asset || values["id"] == target.pkiName
                    || values["wendyosdevice"] == target.asset
                    || values["wendyosdevice"] == target.pkiName
                    || values["displayname"] == target.name
                {
                    matches.insert(service)
                }
            }
        }

        try #require(
            !principals.isEmpty,
            "Expected a live advertisement for the selected device principal"
        )
        for service in principals.union(matches) {
            guard let ports = services[service] else {
                throw AppTerminalError("Missing selected service port")
            }
            for port in ports {
                guard port < Int.max, allowedPorts.contains(port), allowedPorts.contains(port + 1)
                else {
                    throw AppTerminalError(
                        "Unsupported direct Agent ports \(port)/\(port + 1) for \(service)"
                    )
                }
            }
        }
    }

    private static func txtWords(_ value: String) throws -> [String] {
        var words = [String]()
        var word = ""
        var quote: Character?
        var escaped = false
        var started = false

        for character in value {
            if escaped {
                word.append(character)
                escaped = false
                started = true
            } else if character == "\\" {
                escaped = true
                started = true
            } else if let openQuote = quote {
                if character == openQuote {
                    quote = nil
                } else {
                    word.append(character)
                }
            } else if character == "'" || character == "\"" {
                quote = character
                started = true
            } else if character.isWhitespace {
                if started {
                    words.append(word)
                    word = ""
                    started = false
                }
            } else {
                word.append(character)
                started = true
            }
        }

        guard quote == nil, !escaped else { throw AppTerminalError("Malformed DNS-SD TXT record") }
        if started { words.append(word) }
        return words
    }

    static func readDevice(
        _ cli: WendyE2ESession,
        _ args: [String],
        target: Target,
        brokerOnly: Bool = false
    ) async throws -> WendyE2EShellResult {
        let result = try await LocalCLIAssertions.run(
            cli,
            args + target.flags,
            exit: 0,
            brokerOnly: brokerOnly
        )
        if brokerOnly {
            try #require(
                brokerReadSucceeded(
                    success: result.status.isSuccess,
                    stderr: result.normalizedStderr,
                    deviceName: target.name
                ),
                "Expected only the selected target's cloud tunnel notice"
            )
            #expect(!result.stdout.contains("\u{1B}"))
        } else {
            deviceRoute(result, target: target)
        }
        return result
    }

    static func deviceRoute(_ result: WendyE2EShellResult, target: Target) {
        let tunnel = "Connecting to \(target.name) via cloud tunnel...\n"
        var notices = [tunnel]
        if let address = ProcessInfo.processInfo.environment["WENDY_E2E_CLOUD_LAN_ROUTE"] {
            let lan = "Connected to \(target.name) via LAN (\(address)).\n"
            // A slower LAN connection may win after the tunnel attempt begins.
            notices += [lan, tunnel + lan]
        }
        #expect(notices.contains(result.normalizedStderr))
        #expect(!result.stdout.contains("\u{1B}"))
    }
}
