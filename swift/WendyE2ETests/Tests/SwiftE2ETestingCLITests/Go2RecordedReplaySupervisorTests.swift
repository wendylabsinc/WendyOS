import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2RecordedReplaySupervisorTests {
    @Test
    func `builds the replay and recovery commands from one owned run`() throws {
        let prepared = URL(fileURLWithPath: "/private/prepared", isDirectory: true)
        let output = prepared.appendingPathComponent(
            "run-0123456789abcdef0123456789abcdef",
            isDirectory: true
        )
        let cli = URL(fileURLWithPath: "/tools/swift-e2e-testing")
        let plan = try Go2RecordedReplaySupervisor.plan(
            prepared: prepared,
            output: output,
            cli: cli,
            confirmedRobotSerial: "reviewed-serial",
            confirmedBootID: "boot-confirmation",
            confirmedProductUUID: "product-confirmation",
            inheritedEnvironment: ["PATH": "/bin", "UNCHANGED": "value"]
        )

        #expect(
            plan.coordinatorCommand == [
                cli.path,
                "go2-recorded-replay-run",
                "--prepared", prepared.path,
                "--confirm-robot-serial", "reviewed-serial",
                "--output-directory", output.path,
                "--confirm-vm-boot-id", "boot-confirmation",
                "--confirm-vm-product-uuid", "product-confirmation",
            ]
        )
        #expect(
            plan.recoveryCommand == [
                cli.path,
                "go2-replay-recover",
                "--prepared", prepared.path,
                "--output-directory", output.path,
            ]
        )
        #expect(
            plan.recoveryCommand(coordinatorSucceeded: true)
                == plan.recoveryCommand + ["--coordinator-succeeded"]
        )
        #expect(plan.recoveryCommand(coordinatorSucceeded: false) == plan.recoveryCommand)
        #expect(plan.environment["PATH"] == "/bin")
        #expect(plan.environment["UNCHANGED"] == "value")
        #expect(plan.environment["WENDY_SWIFT_E2E_TESTING_BIN"] == cli.path)
        #expect(plan.environment["WENDY_GO2_VM_BOOT_ID"] == "boot-confirmation")
        #expect(plan.environment["WENDY_GO2_VM_PRODUCT_UUID"] == "product-confirmation")
        #expect(plan.environment["WENDY_GO2_RECORDING"] == "/private/prepared/corpus")
        #expect(
            plan.supervisorLog.path
                == "/private/prepared/run-0123456789abcdef0123456789abcdef.supervisor.log"
        )
        #expect(
            plan.recoveryLog.path
                == "/private/prepared/run-0123456789abcdef0123456789abcdef.recovery.log"
        )
        #expect(
            plan.finalLogURL("supervisor.log").path
                == output.appendingPathComponent("supervisor.log").path
        )
        #expect(
            plan.finalLogURL("recovery.log").path
                == output.appendingPathComponent("recovery.log").path
        )
    }

    @Test
    func `omits absent VM confirmations and clears inherited values`() throws {
        let prepared = URL(fileURLWithPath: "/private/prepared", isDirectory: true)
        let output = prepared.appendingPathComponent(
            "run-0123456789abcdef0123456789abcdef",
            isDirectory: true
        )
        let cli = URL(fileURLWithPath: "/tools/swift-e2e-testing")
        let plan = try Go2RecordedReplaySupervisor.plan(
            prepared: prepared,
            output: output,
            cli: cli,
            confirmedRobotSerial: "reviewed-serial",
            confirmedBootID: nil,
            confirmedProductUUID: nil,
            inheritedEnvironment: [
                "WENDY_GO2_VM_BOOT_ID": "stale",
                "WENDY_GO2_VM_PRODUCT_UUID": "stale",
            ]
        )

        #expect(!plan.coordinatorCommand.contains("--confirm-vm-boot-id"))
        #expect(!plan.coordinatorCommand.contains("--confirm-vm-product-uuid"))
        #expect(plan.environment["WENDY_GO2_VM_BOOT_ID"] == "")
        #expect(plan.environment["WENDY_GO2_VM_PRODUCT_UUID"] == "")
    }

    @Test
    func `rejects a run directory outside its prepared replay`() throws {
        let prepared = URL(fileURLWithPath: "/private/prepared", isDirectory: true)
        let cli = URL(fileURLWithPath: "/tools/swift-e2e-testing")

        #expect(throws: (any Error).self) {
            try Go2RecordedReplaySupervisor.plan(
                prepared: prepared,
                output: URL(fileURLWithPath: "/private/run-0123456789abcdef0123456789abcdef"),
                cli: cli,
                confirmedRobotSerial: "reviewed-serial",
                confirmedBootID: nil,
                confirmedProductUUID: nil,
                inheritedEnvironment: [:]
            )
        }
    }

    @Test
    func `rejects an invalid run name or empty physical confirmation`() throws {
        let prepared = URL(fileURLWithPath: "/private/prepared", isDirectory: true)
        let cli = URL(fileURLWithPath: "/tools/swift-e2e-testing")

        for (name, serial) in [
            ("run-short", "reviewed-serial"),
            ("run-0123456789abcdef0123456789abcdef", ""),
        ] {
            #expect(throws: (any Error).self) {
                try Go2RecordedReplaySupervisor.plan(
                    prepared: prepared,
                    output: prepared.appendingPathComponent(name, isDirectory: true),
                    cli: cli,
                    confirmedRobotSerial: serial,
                    confirmedBootID: nil,
                    confirmedProductUUID: nil,
                    inheritedEnvironment: [:]
                )
            }
        }
    }
}
