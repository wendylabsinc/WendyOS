import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2ReplayAdmissionTests {
    private static let bootID = "11111111-1111-4111-8111-111111111111"
    private static let productUUID = "22222222-2222-4222-8222-222222222222"

    @Test
    func `admits only a confirmed non-container recognized VM`() async throws {
        let result = try await Self.admit()
        #expect(result == .init(kind: "kvm", bootID: Self.bootID, productUUID: Self.productUUID))

        for kind in ["kvm", "qemu", "vmware", "oracle", "microsoft", "xen", "parallels"] {
            let admitted = try await Self.admit(probeResults: [
                "--container": .init(exitCode: 1, stdout: "none\n", timedOut: false),
                "--vm": .init(exitCode: 0, stdout: "\(kind)\n", timedOut: false),
            ])
            #expect(admitted.kind == kind)
        }
    }

    @Test
    func `uses the hosted runner exception only after Linux root checks`() async throws {
        let result = try await Self.admit(
            platform: "linux",
            effectiveUID: 0,
            environment: ["GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"],
            readFiles: [:],
            probeResults: [:]
        )
        #expect(result == .init(kind: "github-hosted", bootID: nil, productUUID: nil))

        await #expect(throws: (any Error).self) {
            try await Self.admit(
                platform: "macOS",
                effectiveUID: 0,
                environment: ["GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"],
                readFiles: [:],
                probeResults: [:]
            )
        }
        await #expect(throws: (any Error).self) {
            try await Self.admit(
                platform: "linux",
                effectiveUID: 1000,
                environment: ["GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"],
                readFiles: [:],
                probeResults: [:]
            )
        }
    }

    @Test
    func `requires two distinct canonical non-placeholder identity confirmations`() async throws {
        for invalid in [
            "", "bad", "00000000-0000-0000-0000-000000000000",
            "ffffffff-ffff-ffff-ffff-ffffffffffff",
        ] {
            await #expect(throws: (any Error).self) {
                try await Self.admit(environment: [
                    "WENDY_GO2_VM_BOOT_ID": invalid,
                    "WENDY_GO2_VM_PRODUCT_UUID": Self.productUUID,
                ])
            }
        }
        await #expect(throws: (any Error).self) {
            try await Self.admit(environment: [
                "WENDY_GO2_VM_BOOT_ID": Self.bootID,
                "WENDY_GO2_VM_PRODUCT_UUID": Self.bootID,
            ])
        }
    }

    @Test
    func `rejects changed identities and unreadable identity files`() async throws {
        await #expect(throws: (any Error).self) {
            try await Self.admit(readFiles: [
                "/proc/sys/kernel/random/boot_id": Self.productUUID,
                "/sys/class/dmi/id/product_uuid": Self.productUUID,
            ])
        }
        await #expect(throws: (any Error).self) {
            try await Self.admit(readFiles: [
                "/proc/sys/kernel/random/boot_id": Self.bootID
            ])
        }
    }

    @Test
    func `rejects container detection unless it exits one and reports none`() async throws {
        for outcome in [
            Go2ReplayAdmission.ProbeResult(exitCode: 0, stdout: "none\n", timedOut: false),
            Go2ReplayAdmission.ProbeResult(exitCode: 1, stdout: "docker\n", timedOut: false),
            Go2ReplayAdmission.ProbeResult(exitCode: nil, stdout: "none\n", timedOut: false),
        ] {
            await #expect(throws: (any Error).self) {
                try await Self.admit(probeResults: ["--container": outcome])
            }
        }
    }

    @Test
    func `rejects unsupported VM results and both bounded probe timeouts`() async throws {
        for outcome in [
            Go2ReplayAdmission.ProbeResult(exitCode: 1, stdout: "kvm\n", timedOut: false),
            Go2ReplayAdmission.ProbeResult(exitCode: 0, stdout: "docker\n", timedOut: false),
            Go2ReplayAdmission.ProbeResult(exitCode: 0, stdout: "kvm\n", timedOut: true),
        ] {
            await #expect(throws: (any Error).self) {
                try await Self.admit(probeResults: ["--vm": outcome])
            }
        }
        await #expect(throws: (any Error).self) {
            try await Self.admit(probeResults: [
                "--container": .init(exitCode: 1, stdout: "none\n", timedOut: true)
            ])
        }
    }

    private static func admit(
        platform: String = "linux",
        effectiveUID: Int = 0,
        environment overrides: [String: String] = [:],
        readFiles: [String: String]? = nil,
        probeResults: [String: Go2ReplayAdmission.ProbeResult]? = nil
    ) async throws -> Go2ReplayAdmission.Result {
        var environment = [
            "WENDY_GO2_VM_BOOT_ID": Self.bootID,
            "WENDY_GO2_VM_PRODUCT_UUID": Self.productUUID,
        ]
        environment.merge(overrides) { _, new in new }
        let files =
            readFiles ?? [
                "/proc/sys/kernel/random/boot_id": Self.bootID,
                "/sys/class/dmi/id/product_uuid": Self.productUUID,
            ]
        let probes =
            probeResults ?? [
                "--container": .init(exitCode: 1, stdout: "none\n", timedOut: false),
                "--vm": .init(exitCode: 0, stdout: "kvm\n", timedOut: false),
            ]

        return try await Go2ReplayAdmission.admit(
            platform: platform,
            effectiveUID: effectiveUID,
            environment: environment,
            readFile: { path in
                guard let contents = files[path] else {
                    throw CocoaError(.fileReadNoSuchFile)
                }
                return contents
            },
            probe: { arguments, timeoutSeconds in
                guard timeoutSeconds == 5, let flag = arguments.first,
                    let result = probes[flag]
                else { throw CocoaError(.coderInvalidValue) }
                return result
            }
        )
    }
}
