import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `HTTP app fixture guards` {
    @Test
    func `broker reads require a successful command and only the selected tunnel notice`() {
        let name = "test-device"
        let tunnel = "Connecting to test-device via cloud tunnel...\n"
        let lan = "Connected to test-device via LAN (192.0.2.1:50052).\n"
        for (success, stderr, accepted) in [
            (true, tunnel, true), (true, "", false), (true, lan, false),
            (true, tunnel + lan, false),
            (true, "Connecting to another-device via cloud tunnel...\n", false),
            (false, "sandbox-exec: failed to initialize sandbox\n", false), (false, tunnel, false),
        ] {
            #expect(
                CloudReferenceFixture.brokerReadSucceeded(
                    success: success,
                    stderr: stderr,
                    deviceName: name
                ) == accepted
            )
        }
    }

    @Test
    func `separates the wrapper agent selector from the app HTTP host`() throws {
        let app = try HTTPAppFixture(
            device: "127.0.0.1:50051",
            mode: .prebuiltCompose,
            managedPort: 8080
        )
        #expect(app.device == "127.0.0.1:50051" && app.httpHost == "127.0.0.1" && app.port == 8080)
        for target in [
            "127.0.0.1", "localhost:50051", "127.0.0.1:50052", "192.0.2.5:50051", "vm:test",
        ] {
            #expect(throws: HTTPAppFixture.InvalidManagedTarget.self) {
                try HTTPAppFixture(device: target, mode: .prebuiltCompose, managedPort: 8080)
            }
        }
    }

    @Test
    func `accepts only supported plain LAN hosts`() throws {
        for host in ["wendyos-kb-jetson-orin-nano-004.local", "127.0.0.1", "192.168.50.251"] {
            #expect(try HTTPAppFixture.requireLANDevice(host) == host)
        }
        for selector in [
            "cloud://127.0.0.1:443/tenant/test/asset/test", "vm:test", "docker", "apple-container",
            "wendy-lite:/dev/test", "unix:/tmp/agent.sock", "user@device.local",
            "device.local:50051",
            "[::1]", "::1", "device.local/path", "device..local", "256.1.1.1", "device.local\n",
        ] {
            #expect(throws: HTTPAppFixture.InvalidLANDevice.self) {
                _ = try HTTPAppFixture(device: selector, mode: .prebuiltCompose)
            }
        }
    }

    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_LAN_REJECTION_CONTROL"] == "true"
        )
    )
    func `rejects an explicit Cloud selector before setup or inventory`() async throws {
        let selector = try #require(WendyE2EEnvironment.deviceAddress)
        try #require(selector.hasPrefix("cloud://127.0.0.1:"))
        #expect(throws: HTTPAppFixture.InvalidLANDevice.self) {
            _ = try HTTPAppFixture.scenario()
        }
        try await WendyE2ESession.with(.current) { cli in
            await #expect(throws: HTTPAppFixture.InvalidLANDevice.self) {
                try await HTTPAppFixture.withProject(cli: cli) { _ in
                    Issue.record("Unsupported transport reached the fixture body")
                }
            }
        }
    }
    @Test
    func `keyless inventory permits only its exact target warning`() throws {
        let target = "dedicated-board.local"
        let notice =
            "\(target) is not enrolled: its identity was not verified against a saved device binding, and this connection is not encrypted.\n"
        let ordinary = try HTTPAppFixture(device: target, mode: .prebuiltCompose)
        let keyless = try HTTPAppFixture(
            device: target,
            mode: .prebuiltCompose,
            allowKeylessInventoryWarning: true
        )
        #expect(ordinary.inventoryDiagnosticIsAllowed(""))
        #expect(!ordinary.inventoryDiagnosticIsAllowed(notice))
        #expect(keyless.inventoryDiagnosticIsAllowed(""))
        #expect(keyless.inventoryDiagnosticIsAllowed(notice))
        #expect(!keyless.inventoryDiagnosticIsAllowed(notice + "unexpected diagnostic\n"))
        #expect(
            !keyless.inventoryDiagnosticIsAllowed(
                notice.replacingOccurrences(of: target, with: "other-board.local")
            )
        )
    }

}
