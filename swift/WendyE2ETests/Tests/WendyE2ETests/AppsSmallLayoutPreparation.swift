import Foundation
import Testing
import WendyE2ETesting

#if os(macOS) || os(Linux)
    /// Local Docker preparation, with explicit opt-in and a separately reserved port.
    @Suite(
        .serialized,
        .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .macOS)
    )
    struct AppsSmallLayoutPreparation {
        /** Build/export the three actual scratch images and check their live local responses and failure modes. */
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_PREPARE_SMALL_OUTPUT"]
                    != nil
                    && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_SMALL_CONTROL_PORT"]
                        != nil
                    && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_DOCKER_HOST"] != nil
                    && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_DOCKER_PLUGIN_DIR"]
                        != nil,
                "Requires a new output directory, local Docker/Buildx socket/plugin references and a reserved port"
            )
        )
        func `builds and verifies the requested small ARM64 HTTP fixtures`() async throws {
            let env = ProcessInfo.processInfo.environment
            let output = try #require(env["WENDY_E2E_APPS_PREPARE_SMALL_OUTPUT"])
            let port = try #require(Int(env["WENDY_E2E_APPS_SMALL_CONTROL_PORT"] ?? ""))
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
                try ready.requireSuccess()
                let report = try await AppsSmallLayoutFixture.prepare(
                    cli,
                    output: output,
                    port: port
                )
                #expect(report.images.map(\.version) == ["1.0.0", "2.0.0", "3.0.0"])
                #expect(report.actualHTTPResponses.map(\.version) == ["1.0.0", "2.0.0", "1.0.0"])
                #expect(report.intentionalFailures.count == 2)
                struct Summary: Encodable {
                    let root: String
                    let verified: Bool
                    let layerBytes: [String: [Int64]]
                }
                let summary = Summary(
                    root: output,
                    verified: true,
                    layerBytes:
                        Dictionary(
                            uniqueKeysWithValues: report.images.map {
                                ($0.layout, $0.layers.map(\.size))
                            }
                        )
                )
                print(String(decoding: try JSONEncoder().encode(summary), as: UTF8.self))
            }
        }
    }

#endif
