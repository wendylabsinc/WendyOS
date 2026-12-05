#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    // The launcher selects these backends for different CLI host and fixture configurations.
    enum CacheBackend: String, CaseIterable, Sendable {
        case stock, swift
    }

    private final class CacheFixture: Sendable {
        // Short enough for the Unix socket control on macOS and Linux.
        let root = URL(fileURLWithPath: "/tmp/wendy-cache-" + UUID().uuidString.prefix(12))
        let backend: CacheBackend
        let cli: URL
        let auth: URL
        let seed: URL
        let snapshot: URL
        let session: WendyE2ESession

        static let principal =
            "spiffe://wendy.sh/tenant/11111111-1111-1111-1111-111111111111/device/cache-test"
        static let entry: [String: any Sendable] = [
            "id": "test", "displayName": #"edge ",} ]"#, "hostname": "Orin.LOCAL.",
            "ip": "192.0.2.1", "port": 50052, "mtls": true,
            "orgId": 42, "interfaceName": "en0", "lastSeen": "2026-11-13T00:00:00Z",
        ]

        init(_ backend: CacheBackend) async throws {
            self.backend = backend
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
                    exact-profile) cmp "$WENDY_CONFIG_DIR/config.json" "$CONTROL/auth.json" ;;
                    refuse) printf 'synthetic-private-diagnostic\n' >&2; exit 7 ;;
                    hang) echo "$$" > "$CONTROL/pid"; exec sleep 80 ;;
                    together) touch "$CONTROL/ready"; until test -f "$PEER_READY"; do sleep 0.05; done ;;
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

        static func canonical(_ entry: [String: Any]) throws -> Data {
            try JSONSerialization.data(withJSONObject: entry, options: .sortedKeys)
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
            executable: String? = nil,
            sharedSeed: URL? = nil,
            peerReady: URL? = nil,
            ordinaryProfile: Bool = false
        ) async throws -> WendyE2EShellResult {
            let script = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent()
                .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent(
                    "Scripts/E2EDeviceCache.py"
                )
            var env = environment()
            env["BEHAVIOR"] = behavior
            env["WENDY_AGENT_SOCKET"] = socket
            env["PEER_READY"] = peerReady?.path
            let tool: String
            let prefix: [String]
            switch backend {
            case .stock:
                tool = "python3"
                prefix = [script.path]
            case .swift:
                tool =
                    URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing").path
                prefix =
                    ordinaryProfile ? ["_device-cache", "--ordinary-profile"] : ["_device-cache"]
            }
            return try await session.run(
                executable: tool,
                arguments: prefix + [
                    "--cli", executable ?? cli.path, "--auth-config", auth.path, "--target", target,
                    "--fixture", (sharedSeed ?? seed).path, "--output", snapshot.path,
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
            #expect(
                !leftovers.contains {
                    $0.hasPrefix("wendy-e2e-cache-preflight-") || $0.hasPrefix("wendy-cache-tools.")
                }
            )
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
        private static let scripts = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Scripts")

        private static func runnerFunctions(_ names: [String]) throws -> String {
            let source = try String(
                contentsOf: scripts.appendingPathComponent("E2ETest.sh"),
                encoding: .utf8
            )
            return try names.map { name in
                let start = try #require(source.range(of: "\n\(name)() {")).lowerBound
                let end = try #require(source[start...].range(of: "\n}\n")).upperBound
                return String(source[start..<end])
            }.joined(separator: "\n")
        }

        @Test func limitedAdmissionAndDirectCopyUseTheOriginalUser() async throws {
            let f = try await CacheFixture(.swift)
            let fm = FileManager.default
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let functions = try Self.runnerFunctions([
                "shell_quote", "run_cli_command", "select_limited_auth_command",
                "admit_limited_cli_auth_fixture", "preflight_cli_auth_fixture",
            ])
            let command = functions + "\nadmit_limited_cli_auth_fixture\n"
            let bin = f.root.appendingPathComponent("bin")
            try fm.createDirectory(at: bin, withIntermediateDirectories: false)
            let observer = bin.appendingPathComponent("wendy")
            let script = #"""
                #!/bin/bash
                set -eu
                test "$*" = "--json --device fixture.local device info"
                test "$HOME" != "$CONTROL"
                cmp "$WENDY_CONFIG_DIR/config.json" "$CONTROL/auth.json"
                test -n "$(find "$WENDY_CONFIG_DIR/config.json" -perm 0600 -print)"
                printf done > "$CONTROL/copied"
                printf '{"version":"fixture"}'
                """#
            try script.write(to: observer, atomically: true, encoding: .utf8)
            try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: observer.path)
            func run(
                _ source: URL,
                toolPath: URL,
                repo: URL,
                afterAdmission: String = ""
            ) async throws -> WendyE2EShellResult {
                var env = f.environment()
                env.merge([
                    "CLI_BIN_DIR": bin.path, "CLI_REPO_DIR": repo.path, "CLI_ADDRESS": "",
                    "CLI_DEVICE_CACHE_FIXTURE": "", "CLI_AUTH_CONFIG_PATH": source.path,
                    "AGENT_ADDRESS": "fixture.local", "LIMITED_AUTH": "true",
                    "SUITE_TOOL": toolPath.path,
                ]) { _, fixture in fixture }
                return try await f.session.run(
                    executable: "/bin/bash",
                    arguments: [
                        "-eu", "-c", command + afterAdmission + "\npreflight_cli_auth_fixture",
                    ],
                    environment: env,
                    timeoutSeconds: 10,
                    recording: .privateCommand
                )
            }
            let good = Data("  {\"auth\":[]}\n".utf8)
            try good.write(to: f.auth)
            let copied = f.root.appendingPathComponent("copied")
            let missing = f.root.appendingPathComponent("unprovisioned")
            let actualRepo = Self.scripts.deletingLastPathComponent().deletingLastPathComponent()
            // Older parsers accept --help anywhere, even for an unknown subcommand.
            let stale = bin.appendingPathComponent("swift-e2e-testing")
            let helpOnly = """
                #!/bin/sh
                [ "$#" = 2 ] && [ "$1" = _limited-auth ] && [ "$2" = --help ] || exit 64
                echo 'USAGE: swift-e2e-testing <subcommand>'
                """
            try helpOnly.write(to: stale, atomically: true, encoding: .utf8)
            try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: stale.path)
            try fm.createSymbolicLink(
                atPath: bin.appendingPathComponent("wendy-e2e-process").path,
                withDestinationPath: try WendyE2ESession.processRunnerPath()
            )
            for (candidate, repo) in [(tool, missing), (missing, actualRepo), (stale, actualRepo)] {
                let positive = try await run(f.auth, toolPath: candidate, repo: repo)
                try positive.requireSuccess()
                try fm.removeItem(at: copied)
            }
            let changed = try await run(
                f.auth,
                toolPath: tool,
                repo: missing,
                afterAdmission:
                    #"printf '%s' '{"refreshToken":"synthetic"}' > "$CLI_AUTH_CONFIG_PATH""#
            )
            #expect(changed.status.isFailure)
            #expect(!fm.fileExists(atPath: copied.path))
            let personal = f.root.appendingPathComponent(".wendy/config.json")
            try fm.createDirectory(
                at: personal.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try good.write(to: personal)
            for source in [personal, f.auth] {
                try Data(#"{"refreshToken":"synthetic"}"#.utf8).write(to: f.auth)
                let refused = try await run(source, toolPath: tool, repo: missing)
                #expect(refused.status.isFailure)
                #expect(!refused.stderr.contains("synthetic"))
                #expect(!fm.fileExists(atPath: copied.path))
            }
        }

        @Test(arguments: [false, true])
        func `stock cache caller preserves scoped refusals and the broader profile contract`(
            separateShell: Bool
        )
            async throws
        {
            let f = try await CacheFixture(.swift)
            let files = FileManager.default
            var functions = try Self.runnerFunctions([
                "shell_quote", "run_cli_command", "linux_cache_tool_directory", "run_cache_command",
                "preflight_cli_auth_fixture",
            ])
            if separateShell {
                // Exercise helper transfer into an empty CLI bin directory in CI.
                functions += "\n" + #"run_cli_command() { /bin/bash -c "$1"; }"#
            }
            let bin = f.root.appendingPathComponent("CLI bin")
            try files.createDirectory(at: bin, withIntermediateDirectories: false)
            try files.createSymbolicLink(
                at: bin.appendingPathComponent("wendy"),
                withDestinationURL: f.cli
            )
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")

            func launch(limited: Bool, toolPath: URL, repo: URL) async throws -> WendyE2EShellResult
            {
                var env = f.environment()
                env.merge([
                    "CLI_BIN_DIR": bin.path, "CLI_REPO_DIR": repo.path,
                    "CLI_ADDRESS": separateShell ? "isolated-shell" : "",
                    "CLI_RUN_DIR": f.snapshot.deletingLastPathComponent().path,
                    "CLI_DEVICE_CACHE_FIXTURE": f.seed.path, "CLI_AUTH_CONFIG_PATH": f.auth.path,
                    "DEVICE_ADDRESS": "orin.local", "LIMITED_AUTH": limited ? "true" : "false",
                    // A missing optional static build must still allow the ordinary pair.
                    "PACKAGE_DIR": f.root.path, "SUITE_TOOL": toolPath.path,
                ]) { _, fixture in fixture }
                return try await f.session.run(
                    executable: "/bin/bash",
                    arguments: [
                        "-eu", "-c",
                        functions
                            + "\npreflight_cli_auth_fixture\nprintf '%s' \"$AGENT_INFO_JSON\"",
                    ],
                    environment: env,
                    timeoutSeconds: 10,
                    recording: .privateCommand
                )
            }

            // Successful native calls must work even when the Python driver is absent.
            let cold = try await launch(limited: true, toolPath: tool, repo: f.root)
            try #require(cold.status.isSuccess && cold.stdout.contains(#""version":"controlled""#))
            let seed = try Data(contentsOf: f.seed)
            let warm = try await launch(limited: true, toolPath: tool, repo: f.root)
            try #require(warm.status.isSuccess)
            #expect(files.fileExists(atPath: f.root.appendingPathComponent("input-seed").path))
            #expect(try Data(contentsOf: f.seed) == seed)
            try f.expectRetired()
            try files.removeItem(at: f.snapshot)
            let repo = Self.scripts.deletingLastPathComponent().deletingLastPathComponent()
            try CacheFixture.write(
                [
                    "auth": [[:], [:]],
                    "devicePins": ["orin": ["principal": CacheFixture.principal]],
                ],
                to: f.auth
            )
            for (path, refusal) in [
                (tool, "Use a dedicated single-account fixture"),
                (bin.appendingPathComponent("not-staged"), "at most one Cloud account"),
            ] {
                let refused = try await launch(limited: true, toolPath: path, repo: repo)
                #expect(refused.status.exitCode == 1 && !refused.timedOut)
                #expect(refused.stderr.contains(refusal))
                #expect(!files.fileExists(atPath: f.snapshot.path))
            }
            // Keep each host configuration independent: native cannot find Python,
            // fallback cannot find the native pair.
            for (path, repoPath) in [(tool, f.root), (bin.appendingPathComponent("none"), repo)] {
                try files.removeItem(at: f.seed)
                let cold = try await launch(limited: false, toolPath: path, repo: repoPath)
                try #require(cold.status.isSuccess && cold.stderr.contains("(cold)"))
                let original = try Data(contentsOf: f.seed)
                try #require(
                    try CacheFixture.canonical(f.object(f.snapshot))
                        == CacheFixture.canonical([
                            "version": 1, "devices": [CacheFixture.entry],
                        ])
                )
                let warm = try await launch(limited: false, toolPath: path, repo: repoPath)
                #expect(warm.status.isSuccess && warm.stderr.contains("(seeded)"))
                #expect(try Data(contentsOf: f.seed) == original)
                try f.expectRetired()
            }

            if separateShell {
                // A fixture-provisioned pair works without coordinator binaries or a Python driver.
                for name in ["swift-e2e-testing", "wendy-e2e-process"] {
                    try files.createSymbolicLink(
                        at: bin.appendingPathComponent(name),
                        withDestinationURL: tool.deletingLastPathComponent().appendingPathComponent(
                            name
                        )
                    )
                }
                let absent = f.root.appendingPathComponent("no coordinator binary")
                let installed = try await launch(limited: false, toolPath: absent, repo: f.root)
                try #require(installed.status.isSuccess && installed.stderr.contains("(seeded)"))
                try f.expectRetired()
                try files.removeItem(at: f.snapshot)
                let refused = try await launch(limited: true, toolPath: absent, repo: repo)
                #expect(
                    refused.status.exitCode == 1
                        && refused.stderr.contains("Use a dedicated single-account fixture")
                )
                #expect(!refused.stderr.contains("at most one Cloud account"))
                #expect(!files.fileExists(atPath: f.snapshot.path))

                // Some provisioned tools return successful root help for unknown commands.
                // A cache command predating ordinary profiles is also insufficient for this call.
                let installedTool = bin.appendingPathComponent("swift-e2e-testing")
                try files.removeItem(at: installedTool)
                for usage in [
                    "USAGE: swift-e2e-testing <subcommand>",
                    "USAGE: swift-e2e-testing _device-cache --cli <cli>",
                ] {
                    let script = """
                        #!/bin/sh
                        [ "$1" = _device-cache ] && [ "$2" = --help ] || exit 64
                        echo '\(usage)'
                        """
                    try script.write(to: installedTool, atomically: true, encoding: .utf8)
                    try files.setAttributes(
                        [.posixPermissions: 0o700],
                        ofItemAtPath: installedTool.path
                    )
                    let fallback = try await launch(limited: false, toolPath: absent, repo: repo)
                    #expect(fallback.status.isSuccess && fallback.stderr.contains("(seeded)"))
                    try f.expectRetired()
                }
            }
        }

        @Test(arguments: CacheBackend.allCases)
        func
            `ordinary profiles retain both accounts and require the selected target pin`(
                _ backend: CacheBackend
            ) async throws
        {
            let f = try await CacheFixture(backend)
            // Preserve a noncanonical, CLI-owned config byte for byte. All values are synthetic.
            let bytes = Data(
                #" { "auth":[{"name":"first"},{"name":"second","refreshToken":"synthetic-private-marker"}], "currentContext":"second", "devicePins":{"orin":{"principal":"test-principal"}} } "#
                    .utf8
            )
            try bytes.write(to: f.auth)
            let personal = f.root.appendingPathComponent(".wendy")
            let files = FileManager.default
            try files.createDirectory(at: personal, withIntermediateDirectories: false)
            try files.linkItem(at: f.auth, to: personal.appendingPathComponent("config.json"))
            for mode in ["cold", "seeded"] {
                let success = try await f.prepare(behavior: "exact-profile", ordinaryProfile: true)
                try #require(success.status.isSuccess && success.stderr.contains("(\(mode))"))
                #expect(
                    try f.lines("initial-files")
                        == (mode == "cold" ? ["config.json"] : ["config.json", "devices.json"])
                )
                #expect(
                    !success.stdout.contains("synthetic-private-marker")
                        && !success.stderr.contains("synthetic-private-marker")
                )
                for url in [f.seed, f.snapshot] {
                    #expect(
                        try !String(contentsOf: url, encoding: .utf8).contains(
                            "synthetic-private-marker"
                        )
                    )
                }
                try f.expectRetired()
            }
            #expect(try Data(contentsOf: f.auth) == bytes)
            let seed = try Data(contentsOf: f.seed)
            try files.removeItem(at: f.snapshot)
            let denied = try await f.prepare(behavior: "refuse", ordinaryProfile: true)
            #expect(
                denied.status.exitCode == 1 && denied.stdout.isEmpty
                    && !denied.stderr.contains("synthetic-private-diagnostic")
            )
            try files.removeItem(at: f.root.appendingPathComponent("argv"))
            let wrong = try await f.prepare("foreign.local", ordinaryProfile: true)
            #expect(wrong.status.exitCode == 1 && wrong.stderr.contains("saved device principal"))
            #expect(!files.fileExists(atPath: f.root.appendingPathComponent("argv").path))
            #expect(!files.fileExists(atPath: f.snapshot.path))
            #expect(try Data(contentsOf: f.seed) == seed)
        }

        @Test(
            .enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_CLI"] != nil),
            arguments: CacheBackend.allCases
        )
        func `real CLI selects the named account or refuses to choose in an ambiguous profile`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
            let wendy = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_CLI"]
            )
            let files = FileManager.default
            let binary = f.root.appendingPathComponent("real-wendy")
            try files.createSymbolicLink(
                at: binary,
                withDestinationURL: URL(fileURLWithPath: wendy)
            )
            // Capture the real numeric-device diagnostic inside the private fixture.
            // Product refuses this selector before dialing; its hint uses ResolveAuth.
            let observer = #"""
                #!/bin/sh
                exec "$CONTROL/real-wendy" "$@" >"$CONTROL/observed" 2>&1
                """#
            try observer.write(to: f.cli, atomically: false, encoding: .utf8)
            let accounts: [[String: Any]] = [
                [
                    "name": "first", "cloudGRPC": "127.0.0.1:8100",
                    "certificates": [["organizationId": 100]],
                ],
                [
                    "name": "second", "cloudGRPC": "127.0.0.1:8101",
                    "certificates": [["organizationId": 101]],
                ],
            ]
            let hints = [
                "127.0.0.1:8100/org/100", "127.0.0.1:8101/org/101",
                "<cloud-grpc-host:port>/org/<org-id>",
            ]
            for (i, context) in ["first", "second", ""].enumerated() {
                try CacheFixture.write(
                    [
                        "currentContext": context, "auth": accounts,
                        "devicePins": ["283": ["principal": CacheFixture.principal]],
                    ],
                    to: f.auth
                )
                let refused = try await f.prepare("283", ordinaryProfile: true)
                try #require(refused.status.exitCode == 1 && !refused.timedOut)
                let observed = f.root.appendingPathComponent("observed")
                let diagnostic = try String(contentsOf: observed, encoding: .utf8)
                #expect(diagnostic.contains("is only digits"))
                #expect(
                    hints.filter { diagnostic.contains("cloud://" + $0 + "/asset/283") } == [
                        hints[i]
                    ]
                )
                #expect(refused.stdout.isEmpty && !refused.stderr.contains("cloud://"))
                try files.removeItem(at: observed)
                f.expectUnpublished()
            }
        }

        @Test(arguments: CacheBackend.allCases)
        func `cold preparation emits one target and retires its private HOME`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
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
                    try CacheFixture.canonical(entry) == CacheFixture.canonical(CacheFixture.entry)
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

        @Test(arguments: CacheBackend.allCases)
        func `warm preparation consumes an immutable seed and refreshes the snapshot`(
            _ backend: CacheBackend
        )
            async throws
        {
            let f = try await CacheFixture(backend)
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

        @Test(arguments: CacheBackend.allCases)
        func `host matching trims whitespace one trailing dot and one local suffix`(
            _ backend: CacheBackend
        )
            async throws
        {
            for (target, key) in [
                ("Orin.LOCAL.", "orin"), ("orin.local..", "orin.local."), ("orin...", "orin.."),
            ] {
                let f = try await CacheFixture(backend)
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

        @Test(arguments: CacheBackend.allCases)
        func `malformed and foreign target fixtures fail before invoking the CLI`(
            _ backend: CacheBackend
        )
            async throws
        {
            let f = try await CacheFixture(backend)
            for text in [
                "{", #"{"version":2}"#, #"{"version":1,"e2eTarget":"foreign","devices":[]}"#,
                #"{"version":1,"e2eTarget":"orin.local","devices":[{"hostname":"orin","ip":"192.0.2.1","port":50052},]}"#,
                #"{"version":1,"e2eTarget":"orin.local","devices":[{"hostname":"orin","ip":"192.0.2.1","port":50052.0}]}"#,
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

        @Test(arguments: CacheBackend.allCases)
        func `unusable entries and multiple devices fail before launch`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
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

        @Test(arguments: CacheBackend.allCases)
        func `a failed CLI publishes nothing and retires its HOME`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
            #expect(try await !f.prepare(behavior: "refuse").status.isSuccess)
            f.expectUnpublished()
            try f.expectRetired()
        }

        @Test(arguments: CacheBackend.allCases)
        func `the real preflight deadline expires and retires its HOME`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
            let result = try await f.prepare(behavior: "hang")
            #expect(result.status.exitCode == 1 && !result.timedOut)
            #expect(result.stderr.lowercased().contains("timed out"))
            let pid = try #require(try f.lines("pid").only.flatMap { Int32($0) })
            #expect(kill(pid, 0) == -1 && errno == ESRCH)
            f.expectUnpublished()
            try f.expectRetired()
        }

        @Test(arguments: CacheBackend.allCases)
        func `cached metadata and aliases cannot supply a missing selected binding`(
            _ backend: CacheBackend
        )
            async throws
        {
            let f = try await CacheFixture(backend)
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

        @Test(arguments: CacheBackend.allCases)
        func `ambient socket is rejected before explicit target launch`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
            #expect(
                try await !f.prepare(socket: f.root.appendingPathComponent("other.sock").path)
                    .status.isSuccess
            )
            f.expectUnpublished()
            #expect(
                !FileManager.default.fileExists(atPath: f.root.appendingPathComponent("argv").path)
            )
        }

        @Test(arguments: CacheBackend.allCases)
        func `a competing cold publisher keeps its complete inode and bytes`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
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

        @Test(arguments: CacheBackend.allCases)
        func `scope-qualified IPv6 hints survive a bracketed target`(
            _ backend: CacheBackend
        ) async throws {
            let f = try await CacheFixture(backend)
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
        @Test(arguments: CacheBackend.allCases)
        func `two cold preparations publish one complete seed and independent snapshots`(
            _ backend: CacheBackend
        ) async throws {
            let first = try await CacheFixture(backend)
            let second = try await CacheFixture(backend)
            var entry = CacheFixture.entry
            entry["ip"] = "192.0.2.2"
            try CacheFixture.write(
                ["version": 1, "devices": [entry]],
                to: second.root.appendingPathComponent("discovery")
            )
            async let one = first.prepare(
                behavior: "together",
                peerReady: second.root.appendingPathComponent("ready")
            )
            async let two = second.prepare(
                behavior: "together",
                sharedSeed: first.seed,
                peerReady: first.root.appendingPathComponent("ready")
            )
            let (left, right) = try await (one, two)
            try #require(left.status.isSuccess != right.status.isSuccess)
            let losing = left.status.isSuccess ? right : left
            #expect(losing.stderr.lowercased().contains("fixture appeared"))
            let winner = left.status.isSuccess ? first : second
            let published = try first.object(first.seed)
            #expect(published["e2eTarget"] as? String == "orin.local")
            let route = try #require((published["devices"] as? [[String: Any]])?.only)
            let snapshot = try #require(
                (try winner.object(winner.snapshot)["devices"] as? [[String: Any]])?.only
            )
            #expect(try CacheFixture.canonical(route) == CacheFixture.canonical(snapshot))
            for (fixture, ip) in [(first, "192.0.2.1"), (second, "192.0.2.2")] {
                #expect(
                    (try fixture.object(fixture.snapshot)["devices"] as? [[String: Any]])?.only?[
                        "ip"
                    ] as? String == ip
                )
                try fixture.expectRetired()
            }
        }

        @Test
        func `Swift stages only a dedicated limited profile and publishes only routing fields`()
            async throws
        {
            let f = try await CacheFixture(.swift)
            let canary = "synthetic-private-marker"
            let pins = ["orin": ["principal": CacheFixture.principal]]
            for invalid: [String: Any] in [
                ["auth": [["nested": ["RefreshToken": canary]]]], ["auth": [[:], [:]]],
                ["auth": [["registryPrivateKey": canary]]],
            ] {
                var document = invalid
                document["devicePins"] = pins
                try CacheFixture.write(document, to: f.auth)
                let result = try await f.prepare()
                #expect(
                    !result.status.isSuccess && !result.stderr.contains(canary)
                        && result.stdout.isEmpty
                )
                #expect(
                    !FileManager.default.fileExists(
                        atPath: f.root.appendingPathComponent("argv").path
                    )
                )
                f.expectUnpublished()
            }
            // Noncanonical bytes distinguish copying the checked fixture from re-encoding it.
            try Data(
                " { \"devicePins\" : { \"orin\" : { \"principal\": \"\(CacheFixture.principal)\" } } }\r\n"
                    .utf8
            ).write(to: f.auth)
            var entry = CacheFixture.entry
            entry["unrelatedConfig"] = ["token": canary]
            try CacheFixture.write(
                ["version": 1, "devices": [entry]],
                to: f.root.appendingPathComponent("discovery")
            )
            let success = try await f.prepare(behavior: "exact-profile")
            try #require(success.status.isSuccess)
            #expect(!success.stdout.contains(canary) && !success.stderr.contains(canary))
            for path in [f.seed, f.snapshot] {
                #expect(try !String(contentsOf: path, encoding: .utf8).contains(canary))
            }
        }

        @Test
        func `Swift rejects aliased fixtures and does not decode a selector into a saved pin`()
            async throws
        {
            let f = try await CacheFixture(.swift)
            let files = FileManager.default
            let personal = f.root.appendingPathComponent(".wendy")
            try files.createDirectory(at: personal, withIntermediateDirectories: false)
            try files.linkItem(at: f.auth, to: personal.appendingPathComponent("config.json"))
            let bytes = try Data(contentsOf: f.auth)
            #expect(try await f.prepare().status.exitCode == 1)
            f.expectUnpublished()
            try files.removeItem(at: personal.appendingPathComponent("config.json"))
            try files.linkItem(at: f.auth, to: f.seed)
            #expect(try await f.prepare().status.exitCode == 1)
            #expect(try Data(contentsOf: f.auth) == bytes)
            #expect(!files.fileExists(atPath: f.snapshot.path))
            try files.removeItem(at: f.seed)
            #expect(try await f.prepare("%6Frin.local").status.exitCode == 1)
            #expect(!files.fileExists(atPath: f.root.appendingPathComponent("argv").path))
        }

        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_CLI"] != nil
                    && ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_SERVER"] != nil
            ),
            arguments: CacheBackend.allCases
        )
        func `real CLI retains authority over a cached plaintext address`(
            _ backend: CacheBackend
        ) async throws {
            let cli = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_CLI"])
            let server = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_CACHE_TEST_SERVER"]
            )
            let f = try await CacheFixture(backend)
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
                    if hostname == "cache-test.local" {
                        // A second account does not make the responding plaintext route trusted.
                        try CacheFixture.write(
                            [
                                "auth": [["name": "first"], ["name": "second"]],
                                "currentContext": "second",
                                "devicePins": ["cache-test": ["principal": CacheFixture.principal]],
                            ],
                            to: f.auth
                        )
                        let broad = try await f.prepare(
                            target,
                            executable: cli,
                            ordinaryProfile: true
                        )
                        #expect(broad.status.exitCode == 1 && !broad.timedOut)
                        #expect(
                            broad.stderr.contains(
                                backend == .swift ? "CLI refused" : "non-zero exit status"
                            )
                        )
                    }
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
