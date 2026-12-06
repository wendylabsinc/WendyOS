import Foundation
import Testing
import WendyE2ETesting

/// The protected fixture owns VM lifecycle and pinned artifact routing. The specs
/// run the production CLI and observe the guest directly over its private SSH route.
struct OTAUpdateFixture {
    static var driver: String? { ProcessInfo.processInfo.environment["WENDY_E2E_OTA_FIXTURE"] }
    static var available: Bool { driver?.isEmpty == false }

    let scenario: CLIAndAgentScenario

    init(_ image: String) throws {
        let path = try #require(Self.driver)
        try #require(path.hasPrefix("/") && WendyE2EEnvironment.isolation == .perTest)
        let driver = LocalCLIAssertions.quote(path)
        scenario = CLIAndAgentScenario(
            before: { cli, _ in
                try await cli.sh("\(driver) prepare \(image) \"$PWD/ota\"")
            },
            after: { cli, _ in
                try await cli.sh("\(driver) release \"$PWD/ota\"")
            }
        )
    }

    static func command(
        _ cli: WendyE2ESession,
        _ arguments: String
    ) async throws -> WendyE2EShellResult {
        try await cli.sh(
            """
            set -eu
            test -z "${WENDY_AGENT_SOCKET:-}"
            device=$(cat ota/device)
            test -n "$device"
            proxy=$(cat ota/https-proxy)
            test -n "$proxy" && test -s ota/ca.pem
            HTTPS_PROXY="$proxy" SSL_CERT_FILE="$PWD/ota/ca.pem" \
              timeout 14m wendy --device "$device" --json=false \(arguments)
            """
        ) { $0 }
    }

    static func read(_ cli: WendyE2ESession, _ command: String) async throws -> String {
        try await cli.sh(command) { result in
            try result.requireSuccess()
            return result.normalizedStdout.trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }

    static func guest(_ cli: WendyE2ESession, _ command: String) async throws -> String {
        try await read(
            cli,
            "timeout 30s ssh -o BatchMode=yes -o ConnectTimeout=10 -F ota/ssh_config target "
                + LocalCLIAssertions.quote("set -eu\n" + command)
        )
    }

    struct Boot {
        let id: UUID
        let slot: String
        let label: String
    }

    static func boot(_ cli: WendyE2ESession) async throws -> Boot {
        let bootID = try await guest(cli, "cat /proc/sys/kernel/random/boot_id")
        let status = try await guest(cli, "wendyos-update status --json")
        let object = try FirstAppFixture.object(status)
        let slot = try #require(object["current_slot"] as? String)
        try #require(["A", "B"].contains(slot))
        try #require(object["pending"] == nil || object["pending"] is NSNull)
        let label = try await guest(cli, "sed -n 's/^Build: *//p' /etc/issue | tail -1")
        try #require(!label.isEmpty)
        return Boot(id: try #require(UUID(uuidString: bootID)), slot: slot, label: label)
    }

    static func baseline(
        _ cli: WendyE2ESession,
        updatingTo label: String,
        manifestVersion: String
    ) async throws -> Boot {
        // Read the same pinned master.json through the protected route, independently of CLI selection.
        let bytes = try await read(
            cli,
            """
            set -eu
            proxy=$(cat ota/https-proxy)
            test -n "$proxy"
            curl --fail --silent --show-error --max-time 20 --proxy "$proxy" --noproxy '' \
              --cacert ota/ca.pem https://storage.googleapis.com/wendyos-images-public/pr/42/manifests/master.json
            """
        )
        let devices = try #require(
            try FirstAppFixture.object(bytes)["devices"] as? [String: [String: Any]]
        )
        let model = try await read(cli, "cat ota/device-type")
        let entry = try #require(devices[model])
        let latest = (entry["latest"] as? String).flatMap { $0.isEmpty ? nil : $0 }
        try #require((latest ?? entry["latest_nightly"] as? String) == manifestVersion)
        let before = try await boot(cli)
        try #require(before.label != label)
        _ = try await guest(cli, "test ! -e /data/wendy-agent/last-update-result.json")
        return before
    }

    static func requireCommitted(
        _ cli: WendyE2ESession,
        from before: Boot,
        label: String
    ) async throws {
        // A reboot may leave the independent SSH route a few seconds behind the Agent.
        _ = try await read(
            cli,
            """
            timeout 45s sh -c 'until ssh -o BatchMode=yes -o ConnectTimeout=3 -F ota/ssh_config target true; do sleep 1; done'
            """
        )
        let after = try await boot(cli)
        try #require(after.id != before.id && after.slot != before.slot)
        try #require(after.label == label)
        let receipt = try await guest(cli, "cat /data/wendy-agent/last-update-result.json")
        try #require(try FirstAppFixture.object(receipt)["outcome"] as? String == "committed")
    }
}
