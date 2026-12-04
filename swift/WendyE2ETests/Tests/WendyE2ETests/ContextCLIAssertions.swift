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
            if cli.supportsConnectionObservation {
                let prepared = try await cli.run(executable: "/usr/bin/true", timeoutSeconds: 2)
                try prepared.requireSuccess()
                let fixture = try Fixture(cli)
                defer { fixture.close() }
                do { try await body(fixture) } catch {
                    do { try fixture.finish() } catch let cleanup {
                        throw ObservationFailure(primary: error, observer: cleanup)
                    }
                    throw error
                }
                try fixture.finish()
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
            private let observer: WendyE2ETCPConnectionObserver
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
                let config: [String: Any] = [
                    "currentContext": "alpha", "defaultBuildHost": "build-host-preference-SENTINEL",
                    "analytics": ["enabled": false], "completionPromptDismissed": true,
                    "lastCompletionPromptCheck": "2026-01-01T00:00:00Z",
                    "auth": [
                        Self.account(
                            "alpha",
                            org: 41,
                            certificate: Self.validCertificate,
                            endpoint: observer.endpoint
                        ),
                        Self.account(
                            "beta",
                            org: 73,
                            certificate: Self.expiredCertificate,
                            endpoint: observer.endpoint
                        ),
                    ],
                ]
                originalBytes = try JSONSerialization.data(
                    withJSONObject: config,
                    options: [.prettyPrinted]
                )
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

        func write(_ value: [String: Any]) throws {
            try JSONSerialization.data(withJSONObject: value, options: [.prettyPrinted]).write(
                to: path
            )
        }

        func readConfig() throws -> [String: Any] { try object(Data(contentsOf: path)) }

        func snapshot() throws -> [String: Data] {
            var files: [String: Data] = [:]
            for name in try FileManager.default.subpathsOfDirectory(atPath: directory.path) {
                let file = directory.appendingPathComponent(name)
                if try file.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile == true {
                    files[name] = try Data(contentsOf: file)
                }
            }
            return files
        }

        func expectConfig(_ expected: [String: Any]) throws {
            let matches = try Self.equalJSON(readConfig(), expected)
            // Never put credential dictionaries in assertion diagnostics.
            guard matches else { throw Failure.changedConfiguration }
            let names = Set(try snapshot().keys)
            try #require(names == Set(["config.json", "preserve.txt"]), "unexpected config files")
            try #require(
                try String(
                    contentsOf: directory.appendingPathComponent("preserve.txt"),
                    encoding: .utf8
                ) == "unrelated configuration SENTINEL"
            )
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
            let result = try await cli.run(
                executable: WendyE2ESession.processRunnerPath(),
                arguments: ["--exec-environment", String(entries.count)] + entries + ["wendy"]
                    + arguments,
                timeoutSeconds: 8,
                requireUTF8: true,
                recording: .privateCommand
            )
            _ = try observe()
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

        func observe() throws -> Int {
            #if os(macOS) || os(Linux)
                let count = try observer.drain()
                return contacts.withLock {
                    $0 += count
                    return $0
                }
            #else
                throw WendyOwnedProcessError.unsupportedMachine
            #endif
        }

        func finish() throws {
            #if os(macOS) || os(Linux)
                let count = try observe()
                print(
                    "{\"observerPositiveControl\":\(observer.positiveControl),\"configuredEndpointConnections\":\(count)}"
                )
                guard observer.positiveControl == 1 else { throw Failure.missingPositiveControl }
                guard count == 0 else { throw Failure.endpointContacts(count) }
            #endif
        }

        func close() {
            #if os(macOS) || os(Linux)
                observer.close()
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
