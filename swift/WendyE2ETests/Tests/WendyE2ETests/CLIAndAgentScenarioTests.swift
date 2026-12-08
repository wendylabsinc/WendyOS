import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `device cache fixtures` {
    #if os(macOS) || os(Linux)
        @Test func limitedAuthCopyUsesTheSwiftToolWithoutScriptFallback() async throws {
            let files = FileManager.default
            let home = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try files.createDirectory(at: home, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: home) }
            let source = home.appendingPathComponent("source.json")
            let destination = home.appendingPathComponent("private/config.json")
            let tool = home.appendingPathComponent("swift-e2e-testing")
            try """
            #!/bin/sh
            [ "$#" = 3 ] && [ "$1" = _limited-auth ] || exit 64
            case "$2" in */*) ;; *) exit 65 ;; esac
            case "$3" in */config.json) ;; *) exit 66 ;; esac
                umask 077
            mkdir -p "$(dirname "$3")"
            cp "$2" "$3"
            """.write(to: tool, atomically: true, encoding: .utf8)
            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: tool.path)
            let session = try await WendyE2ESession.begin(for: .current)
            let good = Data("  {\"auth\":[]}\n".utf8)
            try good.write(to: source)
            func copy() async throws -> WendyE2EShellResult {
                let command = CLIAndAgentScenario.limitedAuthCopyCommand(
                    tool: tool.path,
                    source: source.path,
                    destination: destination.path
                )
                return try await session.run(
                    executable: "/bin/sh",
                    arguments: ["-c", command],
                    environment: ["HOME": home.path, "PATH": "/usr/bin:/bin", "TMPDIR": home.path],
                    timeoutSeconds: 10,
                    recording: .privateCommand
                )
            }
            try await copy().requireSuccess()
            #expect(try Data(contentsOf: destination) == good)
            #expect(
                try files.attributesOfItem(atPath: destination.path)[.posixPermissions] as? Int
                    == 0o600
            )
            try files.removeItem(at: destination)
            try files.removeItem(at: tool)
            let unavailable = try await copy()
            #expect(unavailable.status.exitCode == 69)
            #expect(
                unavailable.stderr == "ERROR: Swift limited-auth fixture tool is unavailable.\n"
            )
            #expect(!files.fileExists(atPath: destination.path))

            let powershell = CLIAndAgentScenario.limitedAuthCopyPowerShellCommand(
                tool: #"C:\E2E tools\swift-e2e-testing.exe"#,
                source: #"C:\fixture\source.json"#,
                destination: #"C:\private\config.json"#
            )
            #expect(powershell.contains("$tool = 'C:\\E2E tools\\swift-e2e-testing.exe'"))
            #expect(powershell.contains("Test-Path -LiteralPath $tool -PathType Leaf"))
            #expect(powershell.contains("_limited-auth 'C:\\fixture\\source.json'"))
            #expect(!powershell.localizedCaseInsensitiveContains("python"))
        }
    #endif

    @Test(.enabled(if: WendyE2EEnvironment.cliDeviceCachePath != nil))
    func `copies a separate cache into opted-in device fixtures`() async throws {
        try await CLIAndAgentScenario().run(useDeviceCache: true) { cli, _ in
            try await cli.sh(
                posix:
                    "cat \"$HOME/.wendy/devices.json\" && test ! -e \"$HOME/.wendy/tls-sessions\" && test ! -e \"$HOME/.wendy/known_devices.json\"",
                power:
                    "Get-Content -Raw -LiteralPath (Join-Path $env:HOME '.wendy/devices.json'); if ((Test-Path (Join-Path $env:HOME '.wendy/tls-sessions')) -or (Test-Path (Join-Path $env:HOME '.wendy/known_devices.json'))) { exit 1 }"
            ) { result in
                #expect(result.status.isSuccess)
                let cache = try #require(
                    try JSONSerialization.jsonObject(with: Data(result.stdout.utf8))
                        as? [String: Any]
                )
                #expect((cache["devices"] as? [[String: Any]])?.count == 1)
            }
            // Mutating this HOME must never change the runner's source snapshot.
            try await cli.sh(
                posix: "printf 'modified' > \"$HOME/.wendy/devices.json\"",
                power:
                    "Set-Content -LiteralPath (Join-Path $env:HOME '.wendy/devices.json') -Value 'modified'"
            )
            let source = try #require(WendyE2EEnvironment.cliDeviceCachePath)
            if cli.machine.isLocal {
                let cache = try JSONSerialization.jsonObject(
                    with: Data(contentsOf: URL(fileURLWithPath: source))
                )
                #expect(cache is [String: Any])
            }
        }
    }

    @Test(.enabled(if: WendyE2EEnvironment.isolation != .none))
    func `keeps ordinary and discovery scenarios cold by default`() async throws {
        try await CLIAndAgentScenario().run { cli, _ in
            try await cli.sh(
                posix: "test ! -e \"$HOME/.wendy/devices.json\"",
                power:
                    "if (Test-Path -LiteralPath (Join-Path $env:HOME '.wendy/devices.json')) { exit 1 }"
            ) { result in
                #expect(result.status.isSuccess)
            }
        }
    }

    @Test(
        .enabled(
            if: WendyE2EEnvironment.cliDeviceCachePath != nil
                && !(ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] ?? "").isEmpty
        )
    )
    func `rejects an ambient socket override in opted-in fixtures`() async throws {
        do {
            try await CLIAndAgentScenario().run(useDeviceCache: true) { _, _ in
                Issue.record("The ambient socket override reached the test body.")
            }
            Issue.record("The ambient socket override was accepted.")
        } catch let error as WendyE2EMachineError {
            if case .commandFailed(_, let command, _) = error {
                #expect(command.contains("WENDY_AGENT_SOCKET"))
            } else {
                throw error
            }
        }
    }
}
