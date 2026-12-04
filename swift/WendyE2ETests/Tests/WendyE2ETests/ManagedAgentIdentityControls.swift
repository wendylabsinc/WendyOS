#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    struct ManagedAgentIdentityControls {
        @Test(
            .enabled(
                if: managedHTTPAppTestsEnabled && WendyE2EEnvironment.coverage
                    && WendyE2EMachine.current.os == .linux
            )
        )
        func checksTheActualWrapperAndRefusesAnUnrelatedRunBinaryOrPID() async throws {
            let run = try #require(WendyE2EEnvironment.runDirectory)
            let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
            let pid = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_MANAGED_DATA_PID"]
            )
            let scenario = CLIAndAgentScenario()
            try await scenario.run(authenticated: false) { cli, _ in
                try await HTTPAppFixture.verifyManagedAgent(cli, ["verify", run, bin])
                try await HTTPAppFixture.verifyManagedAgent(cli, ["simulator", run, pid])
                let home = URL(fileURLWithPath: try #require(cli.env["HOME"]))
                let other = home.appendingPathComponent("unrelated-run")
                let privateAgent = other.appendingPathComponent("managed-agent")
                try FileManager.default.createDirectory(
                    at: other,
                    withIntermediateDirectories: false
                )
                try FileManager.default.createDirectory(
                    at: privateAgent,
                    withIntermediateDirectories: false
                )
                try Data(pid.utf8).write(
                    to: privateAgent.appendingPathComponent("pid"),
                    options: .withoutOverwriting
                )
                try Data().write(
                    to: other.appendingPathComponent("wendy-agent"),
                    options: .withoutOverwriting
                )
                let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
                for (args, reason) in [
                    (["verify", run, other.path], "Unexpected Agent executable"),
                    (["verify", other.path, bin], "Agent does not own this run's config"),
                    (["simulator", run, "1"], "Wrong simulator wrapper Agent PID"),
                ] {
                    let result = try await cli.run(
                        executable: tool.path,
                        arguments: ["managed-agent"] + args,
                        timeoutSeconds: 5
                    )
                    #expect(result.status.exitCode == 64)
                    #expect(
                        result.stderr.split(separator: "\n").first.map(String.init) == "Error: "
                            + reason
                    )
                }
                try FileManager.default.removeItem(at: other)
            }
        }
    }
#endif
