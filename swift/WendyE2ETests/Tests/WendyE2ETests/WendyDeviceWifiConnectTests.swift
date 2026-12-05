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
        #if os(Linux) || os(macOS)
        let owned = CLIAndAgentScenario(after: { cli, _ in
            try await PrivateWiFiFixture.checked(cli).clean()
        })
        try await owned.run(authenticated: false) { cli, _ in
            let fixture = try await PrivateWiFiFixture.checked(cli)
            let (secured, open) = (fixture.secured, fixture.open)
            let wifi = ["--json", "--device", "127.0.0.1:50051", "device", "wifi"]
            func output(_ program: String, _ args: [String]) async throws -> String {
                let result = try await cli.run(executable: program, arguments: args, timeoutSeconds: 30)
                try result.requireSuccess()
                return result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            }
            func networks() async throws -> [VisibleNetwork] {
                let text = try await output("wendy", wifi + ["list"])
                let rows = try JSONDecoder().decode([VisibleNetwork].self, from: Data(text.utf8))
                try #require(rows.count == 2 && Set(rows.map(\.ssid)) == [secured, open])
                try #require(rows.first { $0.ssid == secured }?.security == "WPA2")
                try #require(rows.first { $0.ssid == open }?.security == "Open")
                return rows
            }
            func status(_ ssid: String?) async throws {
                let text = try await output("wendy", wifi + ["status"])
                let value = try JSONDecoder().decode(ConnectionStatus.self, from: Data(text.utf8))
                try #require(value.connected == (ssid != nil) && value.ssid == (ssid ?? ""))
            }
            func disconnect() async throws {
                let text = try await output("wendy", wifi + ["disconnect"])
                let value = try JSONDecoder().decode(Disconnect.self, from: Data(text.utf8))
                try #require(value.state == "completed" && value.acknowledged && value.completionConfirmed && value.success)
                let link = try await output("/usr/local/bin/iw", ["dev","wqclient","link"]); try #require(link == "Not connected.")
                try await status(nil)
            }
            func uuid(_ ssid: String) async throws -> String {
                let text = try await output("/usr/local/bin/nmcli", ["-g","connection.uuid","connection","show","id",ssid])
                try #require(UUID(uuidString: text) != nil)
                return text
            }

            let initial = try await networks()
            try #require(initial.allSatisfy { !$0.isKnown && !$0.isConnected })
            try await status(nil)
            let credential = try fixture.passphrase()
            let connected = try await cli.run(executable: "wendy", arguments: wifi + ["connect","--ssid",secured,"--allow-unverified-device","--password",String(decoding: credential, as: UTF8.self)], timeoutSeconds: 30, recording: .privateCommand)
            guard connected.status.isSuccess && !connected.timedOut else { throw AppTerminalError("Secured Wi-Fi connect failed") }
            try await status(secured)
            try await fixture.observe("secured")
            let saved = try await uuid(secured)
            try await disconnect()
            _ = try await output("wendy", wifi + ["connect","--ssid",secured])
            try await status(secured)
            try await fixture.observe("secured")
            let reconnected = try await uuid(secured)
            try #require(reconnected == saved)
            _ = try await output("wendy", wifi + ["connect","--ssid",open,"--password",""])
            try await status(open)
            try await fixture.observe("open")
            let other = try await uuid(open)
            try #require(other != saved)
            _ = try await output("wendy", wifi + ["rank","--ssid",open,"--priority","10"])
            let priority = try await output("/usr/local/bin/nmcli", ["-g","connection.autoconnect-priority","connection","show","uuid",other])
            try #require(priority == "10")
            _ = try await output("wendy", wifi + ["rank","--order",secured + "," + open])
            let ranked = try await networks()
            try #require(ranked.allSatisfy { $0.isKnown })
            try #require(ranked.first { $0.ssid == secured }?.priority == 2)
            try #require(ranked.first { $0.ssid == open }?.priority == 1)
            try #require(ranked.filter(\.isConnected).map(\.ssid) == [open])
            for (id, expected) in [(saved,"2"),(other,"1")] {
                let actual = try await output("/usr/local/bin/nmcli", ["-g","connection.autoconnect-priority","connection","show","uuid",id])
                try #require(actual == expected)
            }
            try await disconnect()
            _ = try await output("wendy", wifi + ["forget","--ssid",secured])
            _ = try await output("wendy", wifi + ["forget","--ssid",open])
            let forgotten = try await networks()
            try #require(forgotten.allSatisfy { !$0.isKnown && !$0.isConnected })
            try await fixture.observe("profiles-removed")
        }
        #else
        throw AppTerminalError("Local Linux Wi-Fi fixture required")
        #endif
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
