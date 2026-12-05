import Foundation
import Synchronization
import Testing
import WendyE2ETesting

// Saved accounts are synthetic. Each fixture observes its configured endpoint
// throughout all fresh CLI processes, including commands that load it from disk.
enum ContextCLIAssertions {
    private struct ObservationFailure: Error {
        let primary: any Error
        let observer: any Error
    }
    static func run(
        _ cli: WendyE2ESession,
        legacyBody: String,
        body: @Sendable (Fixture) async throws -> Void
    ) async throws {
        #if os(macOS) || os(Linux)
            let tools = ProcessInfo.processInfo.environment["WENDY_E2E_CONTEXT_TOOLS_DIR"]
            if cli.supportsConnectionObservation
                || (!cli.machine.isLocal && cli.machine.os != .windows && tools != nil)
            {
                let fixture: Fixture
                if cli.machine.isLocal {
                    let prepared = try await cli.run(executable: "/usr/bin/true", timeoutSeconds: 2)
                    try prepared.requireSuccess()
                    fixture = try Fixture(cli)
                } else {
                    fixture = try await Fixture.remote(cli, tools: tools!)
                }
                defer { fixture.close() }
                var failure: (any Error)?
                do { try await body(fixture) } catch { failure = error }
                do { try await fixture.finish() } catch {
                    failure =
                        failure.map { ObservationFailure(primary: $0, observer: error) } ?? error
                }
                do { try await fixture.shutdown() } catch {
                    if let failure { throw ObservationFailure(primary: failure, observer: error) }
                    throw error
                }
                if let failure { throw failure }
                return
            }
        #endif
        try await LegacyContextCLIAssertions.run(cli, body: legacyBody)
    }

    final class Fixture: Sendable {
        enum Failure: Error, Equatable {
            case unsafeOutput, unsafeArguments, changedConfiguration, missingPositiveControl,
                deadlineExceeded
            case endpointContacts(Int)
        }
        let cli: WendyE2ESession
        let directory: URL
        let path: URL
        let endpoint: String
        let url: String
        private let originalBytes: Data
        private let contacts = Mutex(0)
        #if os(macOS) || os(Linux)
            private let observer: WendyE2ETCPConnectionObserver?
            private let remoteHost: RemoteContextFixture?
        #endif

        var original: [String: Any] {
            get throws { try object(originalBytes) }
        }

        init(_ cli: WendyE2ESession) throws {
            #if os(macOS) || os(Linux)
                let home = try #require(cli.env["HOME"])
                try #require(cli.workingDirectory == home + "/work")
                let observer = try WendyE2ETCPConnectionObserver()
                self.observer = observer
                self.cli = cli
                endpoint = observer.endpoint
                url = "http://" + observer.endpoint
                directory = URL(fileURLWithPath: home).appendingPathComponent(".wendy")
                path = directory.appendingPathComponent("config.json")
                remoteHost = nil
                originalBytes = try Self.seed(endpoint: endpoint)
                try FileManager.default.createDirectory(
                    at: directory,
                    withIntermediateDirectories: true
                )
                try originalBytes.write(to: path)
                try Data("unrelated configuration SENTINEL".utf8).write(
                    to: directory.appendingPathComponent("preserve.txt")
                )
            #else
                throw WendyOwnedProcessError.unsupportedMachine
            #endif
        }

        #if os(macOS) || os(Linux)
            init(_ cli: WendyE2ESession, host: RemoteContextFixture, endpoint: String) throws {
                self.cli = cli
                self.remoteHost = host
                self.observer = nil
                self.endpoint = endpoint
                self.url = "http://" + endpoint
                self.directory = URL(fileURLWithPath: cli.env["HOME"]!).appendingPathComponent(
                    ".wendy"
                )
                self.path = directory.appendingPathComponent("config.json")
                self.originalBytes = try Self.seed(endpoint: endpoint)
            }

            static func remote(
                _ cli: WendyE2ESession,
                tools: String,
                configurationFile: String? = ProcessInfo.processInfo.environment[
                    "WENDY_E2E_SSH_CONFIG"
                ]
            ) async throws -> Fixture {
                let (host, ready) = try await RemoteContextFixture.begin(
                    cli,
                    tools: tools,
                    configurationFile: configurationFile
                )
                do {
                    guard let endpoint = ready.endpoint, ready.positiveControl == 1,
                        endpoint.hasPrefix("127.0.0.1:"), ready.pid != nil
                    else { throw Failure.missingPositiveControl }
                    let fixture = try Fixture(cli, host: host, endpoint: endpoint)
                    _ = try await host.call(
                        ContextFixtureRequest("seed", bytes: fixture.originalBytes)
                    )
                    print("{\"contextFixtureHostPID\":\(ready.pid!),\"observerPositiveControl\":1}")
                    return fixture
                } catch {
                    do { try await host.close() } catch let cleanup {
                        throw ObservationFailure(primary: error, observer: cleanup)
                    }
                    throw error
                }
            }
        #endif

        private static func seed(endpoint: String) throws -> Data {
            let config: [String: Any] = [
                "currentContext": "alpha", "defaultBuildHost": "build-host-preference-SENTINEL",
                "analytics": ["enabled": false], "completionPromptDismissed": true,
                "lastCompletionPromptCheck": "2026-01-01T00:00:00Z",
                "auth": [
                    Self.account(
                        "alpha",
                        org: 41,
                        certificate: Self.validCertificate,
                        endpoint: endpoint
                    ),
                    Self.account(
                        "beta",
                        org: 73,
                        certificate: Self.expiredCertificate,
                        endpoint: endpoint
                    ),
                ],
            ]
            return try JSONSerialization.data(
                withJSONObject: config,
                options: [.prettyPrinted]
            )
        }

        func write(
            _ value: [String: Any],
            isolation: isolated (any Actor)? = #isolation
        ) async throws {
            let bytes = try JSONSerialization.data(withJSONObject: value, options: [.prettyPrinted])
            #if os(macOS) || os(Linux)
                if let remoteHost {
                    _ = try await remoteHost.call(ContextFixtureRequest("write", bytes: bytes))
                    return
                }
            #endif
            try bytes.write(to: path)
        }

        func readConfig(isolation: isolated (any Actor)? = #isolation) async throws -> [String: Any]
        {
            let files = try await snapshot()
            guard let bytes = files["config.json"] else { throw Failure.changedConfiguration }
            return try object(bytes)
        }

        func snapshot() async throws -> [String: Data] {
            #if os(macOS) || os(Linux)
                if let remoteHost {
                    let reply = try await remoteHost.call(ContextFixtureRequest("snapshot"))
                    guard let files = reply.files else {
                        throw ContextFixtureHostError.invalidProtocol
                    }
                    return files
                }
            #endif
            var files: [String: Data] = [:]
            for name in try FileManager.default.subpathsOfDirectory(atPath: directory.path) {
                let file = directory.appendingPathComponent(name)
                if try file.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile == true {
                    files[name] = try Data(contentsOf: file)
                }
            }
            return files
        }

        func expectConfig(
            _ expected: [String: Any],
            isolation: isolated (any Actor)? = #isolation
        ) async throws {
            let files = try await snapshot()
            guard let bytes = files["config.json"], try Self.equalJSON(object(bytes), expected)
            else {
                throw Failure.changedConfiguration
            }
            try #require(
                Set(files.keys) == Set(["config.json", "preserve.txt"]),
                "unexpected config files"
            )
            try #require(files["preserve.txt"] == Data("unrelated configuration SENTINEL".utf8))
        }

        func label(_ name: String) -> String { "org \(name == "alpha" ? 41 : 73) — \(endpoint)" }

        func run(_ arguments: String..., exit: Int = 0) async throws -> WendyE2EShellResult {
            try await run(arguments, exit: exit)
        }

        func run(_ arguments: [String], exit: Int = 0) async throws -> WendyE2EShellResult {
            let inherited = ProcessInfo.processInfo.environment
            let selected = [
                "HOME", "PATH", "GOCOVERDIR", "TMPDIR", "TEMP", "TMP", "SystemRoot", "USERPROFILE",
            ]
            .filter { cli.env[$0] != nil || inherited[$0] != nil }
            let entries =
                selected + [
                    "WENDY_CONFIG_DIR=\(directory.path)", "WENDY_ANALYTICS=false",
                    "WENDY_NO_UPDATE_CHECK=1", "WENDY_SECRET_STORE=file", "CI=1", "NO_COLOR=1",
                ]
            let result: WendyE2EShellResult
            #if os(macOS) || os(Linux)
                if let remoteHost {
                    let reply = try await remoteHost.call(
                        ContextFixtureRequest("run", arguments: arguments)
                    )
                    result = try reply.result(machine: cli.machine)
                } else {
                    result = try await runLocal(arguments, entries: entries)
                }
            #else
                throw WendyOwnedProcessError.unsupportedMachine
            #endif
            _ = try await observe()
            let output = result.stdout + result.stderr
            let safe = Self.isSafe(output)
            guard safe else { throw Failure.unsafeOutput }
            let safeArguments = Self.isSafe(arguments.joined(separator: " "))
            guard safeArguments else { throw Failure.unsafeArguments }
            let facts = try JSONSerialization.data(withJSONObject: [
                "contextCLI": arguments, "exit": result.status.exitCode ?? -1,
            ])
            print(String(decoding: facts, as: UTF8.self))
            guard !result.timedOut else { throw Failure.deadlineExceeded }
            try #require(result.status.exitCode == exit, "incorrect CLI exit")
            if exit == 0 {
                try #require(result.stderr.isEmpty, "unexpected stderr")
            } else {
                try #require(result.stdout.isEmpty, "error wrote stdout")
                try #require(
                    !result.stderr.contains("could not open a new TTY"),
                    "picker attempted"
                )
            }
            return result
        }

        private func runLocal(
            _ arguments: [String],
            entries: [String]
        ) async throws -> WendyE2EShellResult {
            #if os(macOS) || os(Linux)
                try await cli.run(
                    executable: WendyE2ESession.processRunnerPath(),
                    arguments: ["--exec-environment", String(entries.count)] + entries + ["wendy"]
                        + arguments,
                    timeoutSeconds: 8,
                    requireUTF8: true,
                    recording: .privateCommand
                )
            #else
                throw WendyOwnedProcessError.unsupportedMachine
            #endif
        }

        func expectStatus(
            _ result: WendyE2EShellResult,
            current: String? = "alpha",
            names: [String] = ["alpha", "beta"]
        ) throws {
            let expected = status(current: current, names: names)
            let matches = try Self.equalJSON(object(Data(result.stdout.utf8)), expected)
            try #require(matches, "incorrect status facts")
        }

        func status(current: String?, names: [String] = ["alpha", "beta"]) -> [String: Any] {
            var sessions: [[String: Any]] = []
            for (index, name) in names.enumerated() {
                let identity = index == 0 ? "alpha" : "beta"
                var session: [String: Any] = [
                    "context": name, "cloud": url, "cloudGrpc": endpoint,
                    "userId": identity + "-user", "organizationId": index == 0 ? 41 : 73,
                    "principalUri": "fixture:" + identity, "loginPath": "OIDC",
                    "certificate": [
                        "expiresAt": index == 0 ? "9999-01-01T00:00:00Z" : "2001-01-01T00:00:00Z",
                        "expired": index != 0, "expiringSoon": false, "keyAlgorithm": "ECDSA P-256",
                    ],
                ]
                if name == current { session["current"] = true }
                sessions.append(session)
            }
            return ["loggedIn": true, "sessions": sessions]
        }

        func object(_ bytes: Data) throws -> [String: Any] {
            let value = try JSONSerialization.jsonObject(with: bytes)
            guard let object = value as? [String: Any] else { throw InvalidObject() }
            return object
        }

        private struct InvalidObject: Error {}

        // Corelibs Foundation 6.3.2 reports separately parsed equal Booleans
        // unequal through NSDictionary.isEqual(to:). Preserve all JSON values,
        // object keys and array order without that platform-specific bridge.
        static func equalJSON(_ actual: Any, _ expected: Any) throws -> Bool {
            try JSONSerialization.data(withJSONObject: [actual], options: [.sortedKeys])
                == JSONSerialization.data(withJSONObject: [expected], options: [.sortedKeys])
        }

        func observe() async throws -> Int {
            #if os(macOS) || os(Linux)
                if let remoteHost {
                    let reply = try await remoteHost.call(ContextFixtureRequest("observe"))
                    guard let count = reply.contacts else {
                        throw ContextFixtureHostError.invalidProtocol
                    }
                    return count
                }
                let count = try observer!.drain()
                return contacts.withLock {
                    $0 += count
                    return $0
                }
            #else
                throw WendyOwnedProcessError.unsupportedMachine
            #endif
        }

        func finish() async throws {
            #if os(macOS) || os(Linux)
                let count = try await observe()
                let positive: Int
                if let remoteHost {
                    let reply = try await remoteHost.call(ContextFixtureRequest("observe"))
                    positive = reply.positiveControl ?? 0
                } else {
                    positive = observer!.positiveControl
                }
                print(
                    "{\"observerPositiveControl\":\(positive),\"configuredEndpointConnections\":\(count)}"
                )
                guard positive == 1 else { throw Failure.missingPositiveControl }
                guard count == 0 else { throw Failure.endpointContacts(count) }
            #endif
        }

        func close() {
            #if os(macOS) || os(Linux)
                observer?.close()
            #endif
        }

        func shutdown() async throws {
            #if os(macOS) || os(Linux)
                if let remoteHost {
                    do {
                        let reply = try await remoteHost.call(ContextFixtureRequest("finish"))
                        guard reply.positiveControl == 1, let contacts = reply.contacts else {
                            throw Failure.missingPositiveControl
                        }
                        guard contacts == 0 else { throw Failure.endpointContacts(contacts) }
                    } catch {
                        do { try await remoteHost.close() } catch let cleanup {
                            throw ObservationFailure(primary: error, observer: cleanup)
                        }
                        throw error
                    }
                    try await remoteHost.close()
                }
            #endif
        }

        static func isSafe(_ output: String) -> Bool {
            for name in ["alpha", "beta"] {
                for secret in [
                    "API", "REFRESH", "DPOP-PRIVATE", "LITE-PRIVATE", "REGISTRY-PRIVATE",
                    "PEM-PRIVATE",
                ] {
                    if output.contains(name + "-" + secret + "-SENTINEL") { return false }
                }
            }
            return !output.contains("-----BEGIN PRIVATE KEY-----") && !output.contains("\u{1b}")
        }

        private static func account(
            _ name: String,
            org: Int,
            certificate: String,
            endpoint: String
        ) -> [String: Any] {
            let url = "http://" + endpoint
            return [
                "name": name, "cloudDashboard": url, "cloudGRPC": endpoint,
                "oauthIssuer": url + "/realm/fixture", "oauthClientId": "fixture-client",
                "oauthResource": url + "/cloud", "pkiResource": url + "/pki",
                "pkiEndpoint": url + "/pki",
                "oauthExpiresAt": "2001-01-01T00:00:00Z", "apiKey": name + "-API-SENTINEL",
                "refreshToken": name + "-REFRESH-SENTINEL",
                "dpopPrivateKey": name + "-DPOP-PRIVATE-SENTINEL",
                "litePrivateKey": name + "-LITE-PRIVATE-SENTINEL",
                "registryPrivateKey": name + "-REGISTRY-PRIVATE-SENTINEL",
                "registryKeyId": name + "-registry-id",
                "certificates": [
                    [
                        "organizationId": org, "userId": name + "-user",
                        "principalUri": "fixture:" + name,
                        "pemCertificate": certificate, "pemCertificateChain": certificate,
                        "pemPrivateKey": name + "-PEM-PRIVATE-SENTINEL",
                    ]
                ],
            ]
        }

        // Public self-signed certificates only; original signing keys discarded.
        private static let validCertificate = """
            -----BEGIN CERTIFICATE-----
            MIHuMIGWoAMCAQICAicPMAoGCCqGSM49BAMCMAAwIBcNMDAwMTAxMDAwMDAwWhgP
            OTk5OTAxMDEwMDAwMDBaMAAwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAAR+FZf5
            71BlHUEIlt9zRhmDH++NylMBtCjIhWDyf+0qT7cIXdjq26ZjE4OQI2Utw37Okpod
            zRxWWihxQpP5gbf2MAoGCCqGSM49BAMCA0cAMEQCIDfsoWMW6sQad2+qFKEXjySh
            THmMfTo4KKhDv/uP9Jw/AiBRybjOg5GTj+g6T4ZrtUhITD6gSaT0Jkc3Xwuh0cTb
            SQ==
            -----END CERTIFICATE-----

            """
        private static let expiredCertificate = """
            -----BEGIN CERTIFICATE-----
            MIHtMIGUoAMCAQICAgfRMAoGCCqGSM49BAMCMAAwHhcNMDAwMTAxMDAwMDAwWhcN
            MDEwMTAxMDAwMDAwWjAAMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEXHV/JaUB
            HPwyy7oMSrBqcOTFKMzS4IuH1PSKaijywhEilZd02ybzEDshvcyAHYK3JLkceo7o
            lHVI5sI07QpBHDAKBggqhkjOPQQDAgNIADBFAiEA1B5kh88lgisfwFt5R/wAONf2
            wu/6wwXfE6a/HeaMF3UCIEkKIXEUVCvlPkse908r9xNZ+eUikTGW8MlrWeTPli6a
            -----END CERTIFICATE-----

            """
    }
}
