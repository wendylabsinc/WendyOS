#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    private final class CacheFixture: Sendable {
        // Short enough for the Unix socket control on macOS and Linux.
        let root = URL(fileURLWithPath: "/tmp/wendy-cache-" + UUID().uuidString.prefix(12))
        let cli: URL
        let auth: URL
        let seed: URL
        let snapshot: URL
        let session: WendyE2ESession

        static let principal =
            "spiffe://wendy.sh/tenant/11111111-1111-1111-1111-111111111111/device/cache-test"
        static let entry: [String: any Sendable] = [
            "id": "test", "hostname": "Orin.LOCAL.", "ip": "192.0.2.1", "port": 50052, "mtls": true,
            "orgId": 42, "interfaceName": "en0", "lastSeen": "2026-11-13T00:00:00Z",
        ]

        init() async throws {
            cli = root.appendingPathComponent("controlled wendy")
            auth = root.appendingPathComponent("auth.json")
            seed = root.appendingPathComponent("fixture.json")
            snapshot = root.appendingPathComponent("run/device-cache.json")
            session = try await .begin(for: .current)
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            try Self.write(["devicePins": ["orin": ["principal": Self.principal]]], to: auth)
            try Self.write(
                ["version": 1, "devices": [Self.entry, ["hostname": "foreign.local"]]],
                to: root.appendingPathComponent("discovery")
            )
            // This stand-in records its actual input and creates only the two disposable CLI outputs.
            let script = #"""
                #!/bin/sh
                set -eu
                printf '%s\n' "$HOME" > "$CONTROL/home"
                printf '%s\n' "$WENDY_CONFIG_DIR" > "$CONTROL/config-dir"
                printf '%s\n' "$@" > "$CONTROL/argv"
                ls -A "$WENDY_CONFIG_DIR" > "$CONTROL/initial-files"
                if test -f "$WENDY_CONFIG_DIR/devices.json"; then
                    cp "$WENDY_CONFIG_DIR/devices.json" "$CONTROL/input-seed"
                fi
                case "$BEHAVIOR" in
                    refuse) exit 7 ;;
                    hang) exec sleep 80 ;;
                    race) ln "$CONTROL/other-winner" "$CONTROL/fixture.json" ;;
                esac
                cp "$CONTROL/discovery" "$WENDY_CONFIG_DIR/devices.json"
                mkdir "$WENDY_CONFIG_DIR/tls-sessions"
                printf 'synthetic control' > "$WENDY_CONFIG_DIR/tls-sessions/session"
                printf '{"version":"controlled"}\n'
                """#
            try script.write(to: cli, atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700],
                ofItemAtPath: cli.path
            )
        }

        deinit { try? FileManager.default.removeItem(at: root) }

        static func write(_ value: [String: Any], to url: URL) throws {
            try JSONSerialization.data(withJSONObject: value).write(to: url)
        }

        func object(_ url: URL) throws -> [String: Any] {
            try #require(
                JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any]
            )
        }

        func lines(_ name: String) throws -> [String] {
            try String(contentsOf: root.appendingPathComponent(name), encoding: .utf8).split(
                separator: "\n"
            ).map(String.init)
        }

        func environment() -> [String: String] {
            [
                "PATH": ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin",
                "HOME": root.path, "TMPDIR": root.path, "CONTROL": root.path,
                "WENDY_ANALYTICS": "false", "BEHAVIOR": "",
            ]
        }

        func prepare(
            _ target: String = "orin.local",
            behavior: String = "",
            socket: String? = nil,
            executable: String? = nil
        ) async throws -> WendyE2EShellResult {
            let script = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent()
                .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent(
                    "Scripts/E2EDeviceCache.py"
                )
            var env = environment()
            env["BEHAVIOR"] = behavior
            env["WENDY_AGENT_SOCKET"] = socket
            return try await session.run(
                executable: "python3",
                arguments: [
                    script.path, "--cli", executable ?? cli.path,
                    "--auth-config", auth.path, "--target", target, "--fixture", seed.path,
                    "--output", snapshot.path,
                ],
                environment: env,
                timeoutSeconds: 45,
                recording: .privateCommand
            )
        }

        func expectRetired() throws {
            let path = try #require(try lines("home").only)
            #expect(path != root.path && !FileManager.default.fileExists(atPath: path))
            #expect(try lines("config-dir") == [path + "/.wendy"])
            let leftovers = try FileManager.default.contentsOfDirectory(atPath: root.path)
            #expect(!leftovers.contains { $0.hasPrefix("wendy-e2e-cache-preflight-") })
        }

        func expectUnpublished() {
            #expect(!FileManager.default.fileExists(atPath: seed.path))
            #expect(!FileManager.default.fileExists(atPath: snapshot.path))
        }
    }

    extension Array {
        fileprivate var only: Element? { count == 1 ? first : nil }
    }

    @Suite
    struct DeviceCachePreflightTests {
        @Test func `cold preparation emits one target and retires its private HOME`() async throws {
            let f = try await CacheFixture()
            let result = try await f.prepare()
            try #require(result.status.isSuccess)
            #expect(
                result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
                    == #"{"version":"controlled"}"#
            )
            #expect(
                try f.lines("argv") == [
                    "--json", "--device", "orin.local", "device", "info", "--read-only",
                ]
            )
            #expect(try f.lines("initial-files") == ["config.json"])
            try f.expectRetired()
            let prepared = try f.object(f.seed)
            let copy = try f.object(f.snapshot)
            #expect(prepared["e2eTarget"] as? String == "orin.local")
            #expect(copy["e2eTarget"] == nil)
            for document in [prepared, copy] {
                #expect(document["version"] as? Int == 1)
                let entry = try #require((document["devices"] as? [[String: Any]])?.only)
                #expect(
                    try JSONSerialization.data(withJSONObject: entry, options: .sortedKeys)
                        == JSONSerialization.data(
                            withJSONObject: CacheFixture.entry,
                            options: .sortedKeys
                        )
                )
            }
            for file in [f.seed, f.snapshot] {
                #expect(
                    try FileManager.default.attributesOfItem(atPath: file.path)[.posixPermissions]
                        as? Int == 0o600
                )
            }
            #expect(
                try FileManager.default.contentsOfDirectory(
                    atPath: f.snapshot.deletingLastPathComponent().path
                ) == ["device-cache.json"]
            )
        }

        @Test func `warm preparation consumes an immutable seed and refreshes the snapshot`()
            async throws
        {
            let f = try await CacheFixture()
            try #require(try await f.prepare().status.isSuccess)
            var stale = CacheFixture.entry
            stale["ip"] = "192.0.2.99"
            stale["lastSeen"] = "2000-01-01T00:00:00Z"
            try CacheFixture.write(
                ["version": 1, "e2eTarget": "orin.local", "devices": [stale]],
                to: f.seed
            )
            let before = try Data(contentsOf: f.seed)
            try #require(try await f.prepare().status.isSuccess)
            #expect(try Data(contentsOf: f.seed) == before)
            #expect(try f.lines("initial-files") == ["config.json", "devices.json"])
            let initial = try f.object(f.root.appendingPathComponent("input-seed"))
            #expect(initial["e2eTarget"] == nil)
            #expect(
                (initial["devices"] as? [[String: Any]])?.only?["ip"] as? String == "192.0.2.99"
            )
            #expect(
                (try f.object(f.snapshot)["devices"] as? [[String: Any]])?.only?["ip"] as? String
                    == "192.0.2.1"
            )
            try f.expectRetired()
        }

        @Test func `host matching trims whitespace one trailing dot and one local suffix`()
            async throws
        {
            for (target, key) in [
                ("Orin.LOCAL.", "orin"), ("orin.local..", "orin.local."), ("orin...", "orin.."),
            ] {
                let f = try await CacheFixture()
                try CacheFixture.write(
                    ["devicePins": [key: ["principal": CacheFixture.principal]]],
                    to: f.auth
                )
                var entry = CacheFixture.entry
                entry["hostname"] = " " + target + " "
                try CacheFixture.write(
                    ["version": 1, "devices": [entry]],
                    to: f.root.appendingPathComponent("discovery")
                )
                try #require(try await f.prepare(target).status.isSuccess, "\(target)")
            }
        }

        @Test func `malformed and foreign target fixtures fail before invoking the CLI`()
            async throws
        {
            let f = try await CacheFixture()
            for text in [
                "{", #"{"version":2}"#, #"{"version":1,"e2eTarget":"foreign","devices":[]}"#,
            ] {
                try Data(text.utf8).write(to: f.seed)
                #expect(try await !f.prepare().status.isSuccess)
                #expect(!FileManager.default.fileExists(atPath: f.snapshot.path))
                #expect(
                    !FileManager.default.fileExists(
                        atPath: f.root.appendingPathComponent("argv").path
                    )
                )
            }
        }

        @Test func `unusable entries and multiple devices fail before launch`() async throws {
            let f = try await CacheFixture()
            let entry = CacheFixture.entry
            var entries = [[entry, entry]]
            for (key, value): (String, any Sendable) in [
                ("hostname", "foreign.local"), ("ip", "bad"), ("port", 0), ("port", 65536),
                ("port", true),
            ] {
                var changed = entry
                changed[key] = value
                entries.append([changed])
            }
            for devices in entries {
                try CacheFixture.write(
                    ["version": 1, "e2eTarget": "orin.local", "devices": devices],
                    to: f.seed
                )
                #expect(try await !f.prepare().status.isSuccess)
            }
            try CacheFixture.write(
                ["version": 2, "e2eTarget": "orin.local", "devices": [entry]],
                to: f.seed
            )
            #expect(try await !f.prepare().status.isSuccess)
            #expect(
                !FileManager.default.fileExists(atPath: f.root.appendingPathComponent("argv").path)
            )
            #expect(!FileManager.default.fileExists(atPath: f.snapshot.path))
        }

        @Test func `a failed CLI publishes nothing and retires its HOME`() async throws {
            let f = try await CacheFixture()
            #expect(try await !f.prepare(behavior: "refuse").status.isSuccess)
            f.expectUnpublished()
            try f.expectRetired()
        }

        @Test func `the real preflight deadline expires and retires its HOME`() async throws {
            let f = try await CacheFixture()
            let result = try await f.prepare(behavior: "hang")
            #expect(!result.status.isSuccess && !result.timedOut)
            #expect(result.stderr.lowercased().contains("timed out"))
            f.expectUnpublished()
            try f.expectRetired()
        }

        @Test func `cached metadata and aliases cannot supply a missing selected binding`()
            async throws
        {
            let f = try await CacheFixture()
            try #require(try await f.prepare().status.isSuccess)
            try FileManager.default.removeItem(at: f.snapshot)
            try FileManager.default.removeItem(at: f.root.appendingPathComponent("argv"))
            for config: [String: Any] in [
                [:], ["devicePins": ["other": ["principal": CacheFixture.principal]]],
            ] {
                try CacheFixture.write(config, to: f.auth)
                #expect(try await !f.prepare().status.isSuccess)
                #expect(!FileManager.default.fileExists(atPath: f.snapshot.path))
                #expect(
                    !FileManager.default.fileExists(
                        atPath: f.root.appendingPathComponent("argv").path
                    )
                )
            }
        }

        @Test func `ambient socket is rejected before explicit target launch`() async throws {
            let f = try await CacheFixture()
            #expect(
                try await !f.prepare(socket: f.root.appendingPathComponent("other.sock").path)
                    .status.isSuccess
            )
            f.expectUnpublished()
            #expect(
                !FileManager.default.fileExists(atPath: f.root.appendingPathComponent("argv").path)
            )
        }

        @Test func `a competing cold publisher keeps its complete inode and bytes`() async throws {
            let f = try await CacheFixture()
            let other = f.root.appendingPathComponent("other-winner")
            try CacheFixture.write(
                ["version": 1, "e2eTarget": "orin.local", "devices": [CacheFixture.entry]],
                to: other
            )
            let result = try await f.prepare(behavior: "race")
            #expect(!result.status.isSuccess)
            #expect(try Data(contentsOf: f.seed) == Data(contentsOf: other))
            let files = FileManager.default
            #expect(
                try files.attributesOfItem(atPath: f.seed.path)[.systemFileNumber] as? NSNumber
                    == files.attributesOfItem(atPath: other.path)[.systemFileNumber] as? NSNumber
            )
        }

        @Test func `scope-qualified IPv6 hints survive a bracketed target`() async throws {
            let f = try await CacheFixture()
            let host = "fe80::4"
            try CacheFixture.write(
                ["devicePins": [host: ["principal": CacheFixture.principal]]],
                to: f.auth
            )
            var entry = CacheFixture.entry
            entry["hostname"] = host
            entry["ip"] = "fe80::4%en0"
            try CacheFixture.write(
                ["version": 1, "devices": [entry]],
                to: f.root.appendingPathComponent("discovery")
            )
            try #require(try await f.prepare("[fe80::4]:50052").status.isSuccess)
            #expect(
                (try f.object(f.snapshot)["devices"] as? [[String: Any]])?.only?["ip"] as? String
                    == "fe80::4%en0"
            )
        }
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_CLI"] != nil
                    && ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_SERVER"] != nil
            )
        )
        func `real CLI retains authority over a cached plaintext address`() async throws {
            let cli = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_CLI"])
            let server = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_SERVER"]
            )
            let f = try await CacheFixture()
            let config = f.root.appendingPathComponent(".wendy")
            try FileManager.default.createDirectory(
                at: config,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            var env = f.environment()
            env["WENDY_CONFIG_DIR"] = config.path
            let clientEnvironment = env
            try CacheFixture.write([:], to: config.appendingPathComponent("config.json"))
            func endpoint(
                _ socket: String?,
                _ body: @Sendable (String) async throws -> Void
            ) async throws {
                try await f.session.withProcess(
                    executable: server,
                    arguments: socket.map { [$0] } ?? [],
                    environment: clientEnvironment,
                    timeoutSeconds: 30,
                    recording: .privateCommand
                ) { process in
                    var bytes: [UInt8] = []
                    let deadline = ContinuousClock.now.advanced(by: .seconds(5))
                    while !bytes.contains(10) {
                        bytes += try #require(try await process.readStdout(deadline: deadline))
                        try #require(bytes.count < 1024)
                    }
                    try await body(String(decoding: bytes.prefix { $0 != 10 }, as: UTF8.self))
                }
            }
            @Sendable func observe(_ target: String, _ environment: [String: String]) async throws {
                let info = try await f.session.run(
                    executable: cli,
                    arguments: ["--json", "--device", target, "device", "info", "--read-only"],
                    environment: environment,
                    timeoutSeconds: 10,
                    recording: .privateCommand
                )
                try #require(info.status.isSuccess)
                let json = try #require(
                    JSONSerialization.jsonObject(with: Data(info.stdout.utf8)) as? [String: Any]
                )
                #expect(json["version"] as? String == "test-plaintext")
            }
            try await endpoint(nil) { address in
                let port = try #require(Int(address.split(separator: ":").last ?? ""))
                for hostname in ["cache-test.local", "cache-test.local.."] {
                    let target = "\(hostname):\(port)"
                    let entry: [String: Any] = [
                        "id": "cache-test", "displayName": "cache-test", "hostname": hostname,
                        "ip": "127.0.0.1",
                        "port": port, "mtls": true, "lastSeen": "2026-11-13T00:00:00Z",
                    ]
                    try CacheFixture.write(
                        ["version": 1, "devices": [entry]],
                        to: config.appendingPathComponent("devices.json")
                    )
                    try CacheFixture.write(
                        ["version": 1, "e2eTarget": target, "devices": [entry]],
                        to: f.seed
                    )
                    try await observe(target, clientEnvironment)
                    try CacheFixture.write([:], to: f.auth)
                    let missing = try await f.prepare(target, executable: cli)
                    #expect(
                        !missing.status.isSuccess
                            && missing.stderr.contains("existing saved device principal")
                    )
                    try CacheFixture.write(
                        ["devicePins": ["cache-test": ["principal": CacheFixture.principal]]],
                        to: f.auth
                    )
                    let bound = try await f.prepare(target, executable: cli)
                    #expect(!bound.status.isSuccess)
                    #expect(
                        bound.stderr.contains("existing saved device principal")
                            == hostname.hasSuffix("..")
                    )
                    #expect(!FileManager.default.fileExists(atPath: f.snapshot.path))
                }
            }
            let socket = f.root.appendingPathComponent("agent.sock").path
            try await endpoint(socket) { _ in
                let target = "cache-test.local:1"
                var local = clientEnvironment
                local["WENDY_AGENT_SOCKET"] = socket
                try await observe(target, local)
                let rejected = try await f.prepare(target, socket: socket, executable: cli)
                #expect(
                    !rejected.status.isSuccess && rejected.stderr.contains("WENDY_AGENT_SOCKET")
                )
                #expect(!FileManager.default.fileExists(atPath: f.snapshot.path))
            }
        }
    }
#endif
