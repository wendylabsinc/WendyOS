import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device wifi connect'` {
    let scenario = CLIAndAgentScenario()

    /**
     Displays usage for `wendy device wifi connect`. The output includes the
     command synopsis, local flags, inherited global flags, and concise
     descriptions. Help exits successfully, writes to stdout, emits no
     stderr, and leaves configuration, cache, project, cloud, and device
     state untouched.
     */
    @Test
    func `prints command help`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device wifi connect --help") { result in
                #expect(result.status.isSuccess)
                #expect(result.stdout.contains("Connect to a WiFi network"))
                #expect(result.stdout.contains("wendy device wifi connect [flags]"))
                #expect(result.stdout.contains("--ssid"))
                #expect(result.stdout.contains("--password"))
                #expect(result.stdout.contains("--device"))
                #expect(result.stderr == "")
            }
        }
    }

    /**
     `--device` selects the target device hostname and skips discovery and
     pickers.
     */
    @Test(
        .disabled(
            "WDY-1952: explicit-target connection needs a seeded managed agent and simulated WiFi capability without physical radios."
        )
    )
    func `uses explicit device selection without prompting`() async throws {}

    /**
     Without an explicit or configured device in a non-interactive context,
     reports that a device selection is required, emits no prompt escape
     sequences, and performs no device operation.
     */
    @Test
    func `reports missing device selection in non-interactive mode`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device wifi connect --ssid Example --json") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("no device specified"))
                #expect(!result.stderr.contains("Password"))
                #expect(!result.stderr.contains("Select a device"))
            }
        }
    }

    /**
     Connection failures, timeouts, and incompatible agent responses produce
     stderr diagnostics and a failure status. Output does not claim that the
     operation succeeded.
     */
    @Test(
        .disabled(
            "WDY-1952: connection and incompatible-RPC failures need controllable seeded managed-agent responses."
        )
    )
    func `reports unreachable devices without partial success`() async throws {}

    /**
     The owned hwsim client reaches the same managed Agent over loopback while
     Wi-Fi is disconnected. Saved profiles survive reconnect and priority
     changes. Forgetting both profiles leaves the two access points visible.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_QUALIFIED_WIFI"] == "1"))
    func `connects to a WiFi network`() async throws {
        try #require(WendyE2EEnvironment.cliOS == .linux && WendyE2EEnvironment.agentOS == .linux)
        try #require(WendyE2EEnvironment.cliAddress == nil && WendyE2EEnvironment.agentAddress == nil)
        try #require(WendyE2EEnvironment.deviceAddress == "127.0.0.1:50051")
        try #require(WendyE2EEnvironment.isolation == .perTest)
        try #require(ProcessInfo.processInfo.environment["WENDY_AGENT_SOCKET"] == nil)
        try await self.scenario.run(authenticated: false) { cli, _ in
            let fixture = "/run/wendy-e2e-wifi"
            // The packet publishes this directory only after two independently
            // verified associations. Check the live transport before mutations.
            try await cli.sh("""
                set -eu
                test "$(stat -c '%u:%a' \(fixture))" = 0:700
                test "$(readlink /proc/self/ns/net)" = "$(cat \(fixture)/client-netns)"
                test "$(readlink /proc/self/ns/net)" != "$(cat \(fixture)/guest-netns)"
                agent=$(cat "$WENDY_E2E_RUN_DIR/managed-agent/pid")
                test "$(readlink /proc/$agent/ns/net)" = "$(readlink /proc/self/ns/net)"
                agent_mnt=$(readlink /proc/$agent/ns/mnt)
                my_mnt=$(readlink /proc/self/ns/mnt)
                test "$agent_mnt" = "$my_mnt"
                test "$(stat -Lc '%d:%i' /run/dbus/system_bus_socket)" = "$(cat \(fixture)/bus-identity)"
                test "$(ls /sys/class/ieee80211)" = wq-client
                test "$(ls /sys/class/net)" = "$(printf 'lo\\nwqclient')"
                routes4=$(ip route show default)
                routes6=$(ip -6 route show default)
                test -z "$routes4$routes6"
                test -z "${WENDY_AGENT_SOCKET:-}"
                """)
            let tag = try await cli.sh("cat \(fixture)/tag") { result in
                try result.requireSuccess()
                return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            }
            try #require(tag.range(of: #"^[a-f0-9]{8}$"#, options: .regularExpression) != nil && tag.utf8.count == 8)
            let secured = "WQ-\(tag)-A"
            let open = "WQ-\(tag)-B"
            let wifi = "wendy --json --device 127.0.0.1:50051 device wifi"

            func output(_ command: String) async throws -> String {
                try await cli.sh(command) { result in
                    try result.requireSuccess()
                    return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
                }
            }
            func networks() async throws -> [VisibleNetwork] {
                let text = try await output("\(wifi) list")
                let rows = try JSONDecoder().decode([VisibleNetwork].self, from: Data(text.utf8))
                try #require(rows.count == 2 && Set(rows.map(\.ssid)) == [secured, open])
                try #require(rows.first { $0.ssid == secured }?.security == "WPA2")
                try #require(rows.first { $0.ssid == open }?.security == "Open")
                return rows
            }
            func status(_ ssid: String?) async throws {
                let text = try await output("\(wifi) status")
                let value = try JSONDecoder().decode(ConnectionStatus.self, from: Data(text.utf8))
                try #require(value.connected == (ssid != nil) && value.ssid == (ssid ?? ""))
            }
            func disconnect() async throws {
                let text = try await output("\(wifi) disconnect")
                let value = try JSONDecoder().decode(Disconnect.self, from: Data(text.utf8))
                try #require(value.state == "completed" && value.acknowledged && value.completionConfirmed && value.success)
                try await cli.sh("test \"$(iw dev wqclient link)\" = 'Not connected.'")
                try await status(nil)
            }
            func uuid(_ ssid: String) async throws -> String {
                let text = try await output("nmcli -g connection.uuid connection show id \(ssid)")
                try #require(UUID(uuidString: text) != nil)
                return text
            }

            let initial = try await networks()
            try #require(initial.allSatisfy { !$0.isKnown && !$0.isConnected })
            try await status(nil)
            // Only the owned shell sees the fresh passphrase. Suppress the
            // credential-bearing process's streams in case a backend echoes it.
            try await cli.sh("\(wifi) connect --ssid \(secured) --allow-unverified-device --password \"$(cat \(fixture)/passphrase)\" >/dev/null 2>&1")
            try await status(secured)
            try await cli.sh("python3 -I \(fixture)/association.py secured")
            let saved = try await uuid(secured)
            try await disconnect()
            try await cli.sh("\(wifi) connect --ssid \(secured)")
            try await status(secured)
            try await cli.sh("python3 -I \(fixture)/association.py secured")
            let reconnected = try await uuid(secured)
            try #require(reconnected == saved)
            try await cli.sh("\(wifi) connect --ssid \(open) --password ''")
            try await status(open)
            try await cli.sh("python3 -I \(fixture)/association.py open")
            let other = try await uuid(open)
            try #require(other != saved)
            try await cli.sh("\(wifi) rank --ssid \(open) --priority 10")
            let priority = try await output("nmcli -g connection.autoconnect-priority connection show uuid \(other)")
            try #require(priority == "10")
            try await cli.sh("\(wifi) rank --order \(secured),\(open)")
            let ranked = try await networks()
            try #require(ranked.allSatisfy { $0.isKnown })
            try #require(ranked.first { $0.ssid == secured }?.priority == 2)
            try #require(ranked.first { $0.ssid == open }?.priority == 1)
            try #require(ranked.filter(\.isConnected).map(\.ssid) == [open])
            try await cli.sh("""
                set -eu
                test "$(nmcli -g connection.autoconnect-priority connection show uuid \(saved))" = 2
                test "$(nmcli -g connection.autoconnect-priority connection show uuid \(other))" = 1
                """)
            try await disconnect()
            try await cli.sh("\(wifi) forget --ssid \(secured)")
            try await cli.sh("\(wifi) forget --ssid \(open)")
            let forgotten = try await networks()
            try #require(forgotten.allSatisfy { !$0.isKnown && !$0.isConnected })
            try await cli.sh("python3 -I \(fixture)/association.py profiles-removed")
        }
    }

    private struct VisibleNetwork: Decodable {
        let ssid: String
        let security: String
        let isKnown: Bool
        let isConnected: Bool
        let priority: Int?
    }

    private struct ConnectionStatus: Decodable {
        let connected: Bool
        let ssid: String
    }

    private struct Disconnect: Decodable {
        let state: String
        let acknowledged: Bool
        let completionConfirmed: Bool
        enum CodingKeys: String, CodingKey {
            case state, acknowledged, success
            case completionConfirmed = "completion_confirmed"
        }
        let success: Bool
    }

    /**
     For secured networks without `--password`, prompts in an interactive
     terminal without echoing the secret. Non-interactive mode reports that a
     password is required.
     */
    @Test(
        .disabled(
            "WDY-1952: password prompting and redaction need a scripted PTY plus simulated secured-network state."
        )
    )
    func `prompts for missing password only in interactive mode`() async throws {}

    /**
     Prompts for a WiFi network when its SSID is omitted in an interactive
     session.

     The selected network is passed to the connection flow; cancellation leaves
     device networking unchanged.
     */
    @Test(
        .disabled(
            "WDY-1952: omitted SSID intentionally opens a device-backed network picker and needs simulated scan results."
        )
    )
    func `selects a missing SSID interactively`() async throws {}

    /**
     Authentication or association failures report the error and do not replace
     existing working network credentials.
     */
    @Test(
        .disabled(
            "WDY-1952: failed-credential preservation needs seeded neighboring managed-agent network profiles."
        )
    )
    func `does not save failed credentials`() async throws {}

    /**
     Rejects flags that are not part of the command's documented interface.

     The command reports a usage error on stderr and does not perform the
     requested operation.
     */
    @Test
    func `rejects undocumented flags`() async throws {
        try await self.scenario.run(authenticated: false) { cli, _ in
            try await cli.sh("wendy device wifi connect --bogus") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout == "")
                #expect(result.stderr.contains("unknown flag"))
            }
        }
    }

    /**
     Rejects positional arguments because this command is entirely flag-driven.

     The command reports a usage error instead of treating undocumented input as
     a valid request.
     */
    @Test(
        .disabled(
            "WDY-1934: 'wendy device wifi connect' silently accepts positional arguments because the leaf command has no cobra.NoArgs validator."
        )
    )
    func `rejects undocumented positional arguments`() async throws {}
}
