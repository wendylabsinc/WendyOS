import Foundation
import Testing
import WendyE2ETesting

/// Shows information reported by a Wendy agent.
///
/// Synopsis:
///
/// `wendy [--device DEVICE] device info [--check-updates] [--prerelease]`
///
/// `wendy --json [--device DEVICE] device info [--check-updates] [--prerelease]`
///
/// `wendy device info` has two modes:
///
/// - Interactive mode, used in a terminal when JSON output is not active.
/// - Non-interactive JSON mode, used with `--json` or when no interactive terminal is available.
///
/// Options:
///
/// - `--device DEVICE`: Connects to a specific device instead of using `WENDY_DEVICE` or the picker.
/// - `--json`: Emits JSON output and disables interactive prompts.
/// - `--check-updates`: Checks whether a newer agent version is available.
/// - `--prerelease`: Includes prerelease agent builds when checking for updates.
@Suite
struct `'wendy device info'` {
    let scenario = CLIAndAgentScenario()

    // MARK: - Selecting Devices

    /**
     Use this form when the target device is already known. The command connects directly to the selected device and does not open the interactive picker.
     */
    @Test
    func `'--device' selects an explicit device`() async throws {
        try await self.scenario.run(useDeviceCache: true) { cli, agent in
            let agentAddress = agent.machine.address

            let script = Self.withWendyDevice(
                "env-device-that-should-not-be-used.invalid",
                "wendy --device \(agentAddress) device info --json"
            )
            try await cli.sh(posix: script.posix, power: script.power) { result in
                let stdout = result.stdout
                let stderr = result.stderr

                #expect(result.status.isSuccess)
                #expect(stdout.contains("\"version\""))
                #expect(stdout.contains("\"os\""))
                #expect(stdout.contains("\"cpuArchitecture\""))
                #expect(stdout.contains("\"cliVersion\""))
                #expect(result.normalizedStderr == Self.unverifiedNotice(agentAddress))
                #expect(!stdout.contains("Select a device"))
                #expect(!stderr.contains("Select a device"))
                #expect(!stderr.contains("env-device-that-should-not-be-used"))
            }
        }
    }

    /**
     When no explicit device is passed, `WENDY_DEVICE` names the target.
     */
    @Test
    func `uses the device named by WENDY_DEVICE`() async throws {
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address

            let script = Self.withWendyDevice(agentAddress, "wendy device info --json")
            try await cli.sh(posix: script.posix, power: script.power) { result in
                let stdout = result.stdout

                #expect(result.status.isSuccess)
                #expect(stdout.contains("\"version\""))
                #expect(stdout.contains("\"os\""))
                #expect(stdout.contains("\"cpuArchitecture\""))
                #expect(stdout.contains("\"cliVersion\""))
                // The implicit target is never invisible: JSON mode names it in
                // a plain stderr line, keeping stdout pure JSON.
                #expect(
                    result.normalizedStderr == Self.unverifiedNotice(agentAddress) + "Using device \(agentAddress) from WENDY_DEVICE.\n"
                )
                #expect(!stdout.contains("Select a device"))
                #expect(!result.stderr.contains("Select a device"))
            }
        }
    }

    /**
     If neither `--device` nor `WENDY_DEVICE` names a device, interactive mode helps the user choose one. The picker discovers LAN, BLE, and provider-backed devices.
     */
    @Test(.disabled("INTERACTIVE: requires picker harness"))
    func `opens the device picker when no device is selected`() async throws {
        // TODO: implement.
    }

    /**
     Cancelling the picker leaves the user's saved device configuration unchanged and produces no device information summary.
     */
    @Test(.disabled("INTERACTIVE: requires picker harness"))
    func `cancels cleanly from the device picker`() async throws {
        // TODO: implement.
    }

    // MARK: - Printing Output

    /**
     The summary includes the agent version, OS, OS version, CPU architecture, and CLI version. Optional hardware fields appear when the agent reports them.
     */
    @Test(.timeLimit(.minutes(1)))
    func `prints human-readable device information`() async throws {
        // AI: Review the human-readable output for usefulness, not exact text.
        // It should be clean terminal output with coherent labels, no JSON leak,
        // and enough device context for a person to identify the target.
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address

            try await cli.pty("wendy --device \(agentAddress) device info") { result in
                let stdout = result.stdout

                #expect(result.status.isSuccess)
                #expect(stdout.contains("Agent Version:"))
                #expect(stdout.contains("OS:"))
                #expect(stdout.contains("Architecture:"))
                #expect(stdout.contains("CLI Version:"))
                #expect(result.stderr == "")
                #expect(!stdout.contains("Select a device"))
                #expect(!stdout.contains("\"version\""))
            }
        }
    }

    /**
     JSON mode is the automation contract. It emits one JSON object and does not use terminal UI, prompt text, or interactive update prompts.
     */
    @Test
    func `'--json --device' prints JSON device information`() async throws {
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address

            try await cli.sh("wendy --json --device \(agentAddress) device info") { result in
                let stdout = result.stdout

                #expect(result.status.isSuccess)
                #expect(result.normalizedStderr == Self.unverifiedNotice(agentAddress))
                #expect(!stdout.contains("Select a device"))
                #expect(!stdout.localizedCaseInsensitiveContains("update"))

                let json = try #require(
                    try JSONSerialization.jsonObject(with: Data(stdout.utf8))
                        as? [String: Any]
                )
                let version = try #require(json["version"] as? String)
                let os = try #require(json["os"] as? String)
                let cpuArchitecture = try #require(json["cpuArchitecture"] as? String)
                let cliVersion = try #require(json["cliVersion"] as? String)

                #expect(!version.isEmpty)
                #expect(!os.isEmpty)
                #expect(!cpuArchitecture.isEmpty)
                #expect(!cliVersion.isEmpty)
                #expect(json["hasGpu"] is Bool)
            }
        }
    }

    /**
     When the CLI is not attached to an interactive terminal, `device info` behaves like `--json`: it avoids prompts and emits machine-readable output. Stderr carries one plain line naming the device it used.
     */
    @Test
    func `non-interactive mode prints JSON device information`() async throws {
        try await self.scenario.run(useDeviceCache: true) { cli, agent in
            let agentAddress = agent.machine.address

            let script = Self.withWendyDevice(agentAddress, "wendy device info")
            try await cli.sh(posix: script.posix, power: script.power) { result in

                #expect(result.status.isSuccess)
                // JSON mode keeps stdout pure JSON; stderr carries only plain
                // notices, ending with the device the command acted on.
                #expect(
                    result.normalizedStderr == Self.unverifiedNotice(agentAddress) + "Using device \(agentAddress) from WENDY_DEVICE.\n"
                )
                #expect(!result.stdout.contains("Select a device"))

                let json = try #require(
                    try JSONSerialization.jsonObject(with: Data(result.stdout.utf8))
                        as? [String: Any]
                )
                let version = try #require(json["version"] as? String)
                let os = try #require(json["os"] as? String)
                let cpuArchitecture = try #require(json["cpuArchitecture"] as? String)
                let cliVersion = try #require(json["cliVersion"] as? String)

                #expect(!version.isEmpty)
                #expect(!os.isEmpty)
                #expect(!cpuArchitecture.isEmpty)
                #expect(!cliVersion.isEmpty)
                #expect(json["hasGpu"] is Bool)
            }
        }
    }

    // MARK: - Handling Configuration Errors

    /**
     Device selection depends on the user's Wendy CLI configuration. If that configuration cannot be parsed, the command reports the configuration problem instead of opening the picker or contacting an agent.
     */
    @Test
    func `reports invalid CLI configuration before selecting a device`() async throws {
        try await self.scenario.run { cli, _ in
            try await cli.sh(
                posix: """
                    mkdir -p "$HOME/.wendy"
                    printf '{ invalid json\n' > "$HOME/.wendy/config.json"
                    """,
                power: """
                    New-Item -ItemType Directory -Force -Path (Join-Path $env:HOME '.wendy') | Out-Null
                    Set-Content -LiteralPath (Join-Path $env:HOME '.wendy/config.json') -Value '{ invalid json'
                    """
            )

            try await cli.sh("wendy device info --json") { result in
                let stderr = result.stderr

                #expect(!result.status.isSuccess)
                #expect(result.stdout == "")
                #expect(stderr.contains("parsing config"))
                #expect(stderr.contains("invalid character"))
                #expect(!stderr.contains("Select a device"))
                #expect(!stderr.contains("getting agent version"))
            }
        }
    }

    // MARK: - Handling Missing or Unreachable Devices

    /**
     JSON mode never opens the interactive picker. If no device is given, the command fails with a configuration diagnostic.
     */
    @Test
    func `'--json' reports a missing device without prompting`() async throws {
        try await self.scenario.run { cli, _ in
            try await cli.sh("wendy device info --json") { result in

                #expect(!result.status.isSuccess)
                #expect(result.stdout == "")
                #expect(
                    result.stderr.contains(
                        "no device specified; use --device flag"
                    )
                )
                #expect(!result.stderr.contains("Select a device"))
            }
        }
    }

    /**
     An explicit `--device` value is treated as the intended target. Connection failure is reported for that device instead of falling back to discovery.
     */
    @Test
    func `'--device' reports an unreachable device`() async throws {
        try await self.scenario.run { cli, _ in
            try await cli.sh(
                "wendy --device definitely-not-a-wendy-device.invalid device info --json"
            ) { result in
                let stderr = result.stderr

                #expect(!result.status.isSuccess)
                #expect(result.stdout == "")
                // A name that does not resolve is its own failure class (exit 5),
                // named for the device rather than in the resolver's words.
                #expect(stderr.contains("\"code\":\"device_not_resolved\""))
                #expect(
                    result.readableStderr.contains(
                        "Could not resolve device host definitely-not-a-wendy-device.invalid."
                    )
                )
                #expect(!stderr.contains("Select a device"))
            }
        }
    }

    /**
     Some discovered devices do not expose the Wendy agent information API. Selecting one of those devices produces a clear unsupported-target diagnostic instead of a partial information summary.
     */
    @Test(.disabled("INTERACTIVE: requires selectable unsupported target"))
    func `reports an unsupported selected target`() async throws {
        // TODO: implement.
    }

    // MARK: - Checking for Updates

    /**
     With `--check-updates`, the command compares the connected agent to the selected release channel and reports whether an update is available.
     */
    @Test(.timeLimit(.minutes(1)))
    func `'--check-updates' reports update status`() async throws {
        // AI: Review the update-check wording for ambiguity. The output should
        // clearly distinguish current device information from update status and
        // should not overpromise when no update is available.
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address

            try await cli.pty("wendy --device \(agentAddress) device info --check-updates") {
                result in
                let stdout = result.stdout

                #expect(result.status.isSuccess)
                #expect(stdout.contains("Agent Version:"))
                #expect(stdout.contains("CLI Version:"))
                #expect(
                    stdout.contains("Update available:")
                        || stdout.contains("Agent is up to date.")
                )
                #expect(result.stderr == "")
            }
        }
    }

    /**
     JSON update checks add stable fields for the latest version and whether it is newer than the connected agent.
     */
    @Test
    func `'--json --check-updates' includes update status fields`() async throws {
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address

            try await cli.sh(
                "wendy --json --device \(agentAddress) device info --check-updates"
            ) { result in

                #expect(result.status.isSuccess)
                #expect(result.normalizedStderr == Self.unverifiedNotice(agentAddress))

                let json = try #require(
                    try JSONSerialization.jsonObject(with: Data(result.stdout.utf8))
                        as? [String: Any]
                )
                let latestVersion = try #require(json["latestVersion"] as? String)

                #expect(!latestVersion.isEmpty)
                #expect(json["updateAvailable"] is Bool)
                #expect(json["version"] is String)
                #expect(json["cliVersion"] is String)
            }
        }
    }

    /**
     `--prerelease` changes the update channel used by `--check-updates` while keeping the output format unchanged.
     */
    @Test
    func `'--prerelease --check-updates' checks prerelease updates`() async throws {
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address

            try await cli.sh(
                "wendy --json --device \(agentAddress) device info --check-updates --prerelease"
            ) { result in

                #expect(result.status.isSuccess)
                #expect(result.normalizedStderr == Self.unverifiedNotice(agentAddress))

                let json = try #require(
                    try JSONSerialization.jsonObject(with: Data(result.stdout.utf8))
                        as? [String: Any]
                )
                let latestVersion = try #require(json["latestVersion"] as? String)

                #expect(!latestVersion.isEmpty)
                #expect(json["updateAvailable"] is Bool)
                #expect(json["version"] is String)
                #expect(json["cliVersion"] is String)
            }
        }
    }

    /**
     Update checks depend on the release source being reachable and returning a valid response. If the release source fails, the command reports the update-check failure rather than inventing an update status.
     */
    @Test
    func `'--check-updates' reports update-source failure`() async throws {
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address
            let noProxy = Self.noProxyValue(for: agentAddress)

            try await cli.sh(
                posix:
                    "NO_PROXY=\(noProxy) HTTPS_PROXY=http://127.0.0.1:1 wendy --json --device \(agentAddress) device info --check-updates",
                power: """
                    $env:NO_PROXY = '\(noProxy)'
                    $env:HTTPS_PROXY = 'http://127.0.0.1:1'
                    wendy --json --device \(agentAddress) device info --check-updates
                    """
            ) { result in
                let stderr = result.stderr

                #expect(!result.status.isSuccess)
                #expect(result.stdout == "")
                #expect(stderr.contains("checking for updates"))
                #expect(stderr.contains("fetching latest release"))
                #expect(!stderr.contains("latestVersion"))
                #expect(!stderr.contains("updateAvailable"))
            }
        }
    }

    /// The notice a signed-out CLI prints on a plaintext connection to a device
    /// it has no saved identity for. It names the host without the port.
    private static func unverifiedNotice(_ address: String) -> String {
        let parts = address.split(separator: ":")
        let host = parts.count == 2 ? String(parts[0]) : address
        return "The connection to \(host) is unencrypted and Wendy could not verify the identity of the device.\n"
    }

    /// The command with `WENDY_DEVICE` set to `device` for that command only.
    private static func withWendyDevice(
        _ device: String,
        _ command: String
    ) -> (
        posix: String,
        power: String
    ) {
        let posixDevice = "'" + device.replacingOccurrences(of: "'", with: "'\\''") + "'"
        let powerDevice = "'" + device.replacingOccurrences(of: "'", with: "''") + "'"
        return (
            posix: "WENDY_DEVICE=\(posixDevice) \(command)",
            power: """
            $env:WENDY_DEVICE = \(powerDevice)
            \(command)
            """
        )
    }

    private static func noProxyValue(for agentAddress: String) -> String {
        guard let parsed = URLComponents(string: "wendy://\(agentAddress)"),
            let host = parsed.host
        else {
            return agentAddress
        }

        var entries = [host, agentAddress]
        if let port = parsed.port {
            entries.append("\(host):\(port + 1)")
        }
        return entries.joined(separator: ",")
    }
}
