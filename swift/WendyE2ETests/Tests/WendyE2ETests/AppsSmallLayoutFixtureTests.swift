import Foundation
import Testing
import WendyE2ETesting

#if os(macOS) || os(Linux)
    @Suite(
        .serialized,
        .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .macOS)
    )
    struct AppsSmallLayoutFixtureTests {
        /** Existing output, symlink source and missing input fail before Docker or output mutation. */
        @Test
        func `refuses existing output and unsafe or missing source without a verification report`()
            async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
                try ready.requireSuccess()
                try AppsFixtureFiles.withRoot(cli) { files in
                    try files.makeDirectory("existing", allowExisting: false)
                    try files.makeDirectory("bad-source", allowExisting: false)
                    try files.write(Data("control".utf8), to: "existing/control")
                    try files.requireSymbolicLink("bad-source/main.go", to: "/dev/null")
                    try files.write(Data("FROM scratch".utf8), to: "bad-source/Dockerfile")
                }
                let cwd = try #require(cli.workingDirectory)
                await #expect(throws: AppsSmallLayoutFixture.Failure.outputExists) {
                    try await AppsSmallLayoutFixture.prepare(
                        cli,
                        output: cwd + "/existing",
                        port: 49363
                    )
                }
                await #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                    try await AppsSmallLayoutFixture.prepare(
                        cli,
                        output: cwd + "/new",
                        port: 49363,
                        source: cwd + "/bad-source"
                    )
                }
                let removedSource = try await cli.run(
                    executable: "/bin/rm",
                    arguments: ["bad-source/main.go"],
                    timeoutSeconds: 180
                )
                try removedSource.requireSuccess()
                await #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                    try await AppsSmallLayoutFixture.prepare(
                        cli,
                        output: cwd + "/new",
                        port: 49363,
                        source: cwd + "/bad-source"
                    )
                }
                try await cli.sh(
                    "test \"$(cat existing/control)\" = control && test ! -e existing/local-verification.json && test ! -e new"
                )
            }
        }

        /** A real Buildx parser refusal keeps its nonzero exit and removes the newly owned builder. */
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_DOCKER_HOST"] != nil,
                "Requires an exclusively reserved local Docker engine and installed Buildx"
            )
        )
        func `keeps a real failed build red and removes its owned builder`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
                try ready.requireSuccess()
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.makeDirectory("broken-source", allowExisting: false)
                }
                let cwd = try #require(cli.workingDirectory)
                let source = try AppsFixtureFiles.withDirectory(
                    cli,
                    path: AppsSmallLayoutFixture.sourceDirectory
                ) {
                    try $0.read("main.go")
                }
                try AppsFixtureFiles.withRoot(cli) { files in
                    try files.write(source, to: "broken-source/main.go")
                    try files.write(
                        Data("FROM scratch\nNOT_A_DOCKER_INSTRUCTION true\n".utf8),
                        to: "broken-source/Dockerfile"
                    )
                }
                let port = try #require(
                    Int(
                        ProcessInfo.processInfo.environment["WENDY_E2E_APPS_SMALL_CONTROL_PORT"]
                            ?? ""
                    )
                )
                let environment = try AppsSmallLayoutFixture.environment(cli)
                let arguments =
                    environment.sorted(by: { $0.key < $1.key }).map { "\($0.key)=\($0.value)" }
                    + ["docker", "buildx", "ls", "--format", "{{.Name}}"]
                let before = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: arguments,
                    timeoutSeconds: 30
                )
                try before.requireSuccess()
                do {
                    _ = try await AppsSmallLayoutFixture.prepare(
                        cli,
                        output: cwd + "/failed-output",
                        port: port,
                        source: cwd + "/broken-source"
                    )
                    Issue.record("An invalid Dockerfile unexpectedly built")
                } catch let failure as AppsSmallLayoutFixture.CommandFailure {
                    #expect(failure.code != 0)
                    #expect(failure.command.contains("buildx build"))
                    #expect(failure.stderr.lowercased().contains("unknown instruction"))
                }
                let after = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: arguments,
                    timeoutSeconds: 30
                )
                try after.requireSuccess()
                #expect(after.stdout == before.stdout)
                try await cli.sh(
                    "test ! -e failed-output/local-verification.json && test -s failed-output/context-A/server"
                )
            }
        }

        /** Real retained image, real containers and a local verifier error exercise exceptional cleanup. */
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_VERIFIED_SMALL_ROOT"]
                    != nil,
                "Requires the output from a successful small-image preparation"
            )
        )
        func `removes owned containers after real response mismatch and verifier failure`()
            async throws
        {
            struct VerifierFailure: Error {}
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
                try ready.requireSuccess()
                let root = try #require(
                    ProcessInfo.processInfo.environment["WENDY_E2E_APPS_VERIFIED_SMALL_ROOT"]
                )
                let report = try AppsFixtureFiles.withDirectory(cli, path: root) { files in
                    try JSONDecoder().decode(
                        AppsSmallLayoutFixture.Report.self,
                        from: files.read("local-verification.json")
                    )
                }
                let image = try #require(report.images.first)
                let environment = try AppsSmallLayoutFixture.environment(cli)
                let attempt = "cleanup-" + UUID().uuidString.lowercased()
                let port = try #require(
                    Int(
                        ProcessInfo.processInfo.environment["WENDY_E2E_APPS_SMALL_CONTROL_PORT"]
                            ?? ""
                    )
                )
                let variables = [
                    "E2E_APP_ID": "owned-local-control", "E2E_ATTEMPT": attempt,
                    "DISPLAY_UNIT": "celsius", "FILE_ONLY": "local-file",
                    "E2E_HTTP_PORT": String(port),
                ]
                await #expect(throws: VerifierFailure.self) {
                    try await AppsSmallLayoutFixture.withContainer(
                        cli,
                        tag: image.tag,
                        attempt: attempt,
                        variables: variables,
                        environment: environment
                    ) { _ in
                        throw VerifierFailure()
                    } as Void
                }
                await #expect(throws: AppsSmallLayoutFixture.Failure.invalidResponse) {
                    try await AppsSmallLayoutFixture.withContainer(
                        cli,
                        tag: image.tag,
                        attempt: attempt,
                        variables: variables,
                        port: port,
                        environment: environment
                    ) { _ in
                        try await AppsSmallLayoutFixture.response(
                            cli,
                            port: port,
                            expected:
                                .init(
                                    app: "owned-local-control",
                                    attempt: attempt,
                                    version: "2.0.0",
                                    unit: "celsius",
                                    fileOnly: "local-file"
                                )
                        )
                    }
                }
                let remaining = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: environment.sorted(by: { $0.key < $1.key }).map {
                        "\($0.key)=\($0.value)"
                    } + [
                        "docker", "ps", "--all",
                        "--filter", "label=sh.wendy.e2e.small=\(attempt)", "--format", "{{.ID}}",
                    ],
                    timeoutSeconds: 30
                )
                try remaining.requireSuccess()
                #expect(remaining.stdout.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
            }
        }
    }

#endif
