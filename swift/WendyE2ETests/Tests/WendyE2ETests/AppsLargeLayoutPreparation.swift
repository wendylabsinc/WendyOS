import Foundation
import Testing
import WendyE2ETesting

/// Offline fixture entry point. The requested new output is deliberately retained
/// for a later authorized publication; no Cloud, Docker or device is contacted.
@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .macOS))
struct AppsLargeLayoutPreparation {
    /** Prepare a new padded single-layer OCI layout from the explicitly supplied real scratch image. */
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_PREPARE_LARGE_BASE"] != nil
                && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_PREPARE_LARGE_OUTPUT"]
                    != nil,
            "Requires an explicit verified small ARM64 base and a new owned output path"
        )
    )
    func `prepares the requested offline large OCI fixture`() async throws {
        let env = ProcessInfo.processInfo.environment
        let base = try #require(env["WENDY_E2E_APPS_PREPARE_LARGE_BASE"])
        let output = try #require(env["WENDY_E2E_APPS_PREPARE_LARGE_OUTPUT"])
        let size = try #require(Int(env["WENDY_E2E_APPS_PREPARE_LARGE_PADDING_MIB"] ?? "48"))
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            let result = try await AppsLargeLayoutFixture.prepare(
                cli,
                base: base,
                output: output,
                paddingMiB: size
            )
            print(String(decoding: try JSONEncoder().encode(result), as: UTF8.self))
        }
    }
}
