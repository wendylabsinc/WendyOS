import Foundation
import Testing
import WendyE2ETesting

#if os(macOS) || os(Linux)
    @Suite(
        .serialized,
        .enabled(
            if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows
                && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_DOCKER_HOST"] != nil
                && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_DOCKER_PLUGIN_DIR"] != nil
        )
    )
    struct AppsBuilderFixtureTests {
        /** Real init plus the publication context helper builds A; success cleanup removes only this test's builder. */
        @Test
        func `sets up a real publish context and cleans its builder after success`() async throws {
            try await Self.withSession { cli in
                let baseline = try await Self.builders(cli)
                let containers = try await Self.containers(cli)
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.makeDirectory("New Project", allowExisting: false)
                }
                let project = try #require(cli.workingDirectory) + "/New Project"
                let initResult = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: [
                        "-C", project, "wendy", "init", "--here", "--target", "wendyos",
                        "--language", "python", "--git-init", "no", "--assistant", "skip",
                        "--no-extra-entitlements",
                    ],
                    timeoutSeconds: 30
                )
                try initResult.requireSuccess()
                try await AppsBuilderFixture.withBuilder(cli) {
                    try await AppsBuilderFixture.writeSmallContext(cli, directory: "New Project")
                    try await Self.createBuilder(cli)
                    try await Self.build(cli, directory: "New Project")
                    #expect(try await Self.version(cli) == "1.0.0")
                    let cwd = try #require(cli.workingDirectory)
                    let image = try AppsFixtureFiles.withDirectory(
                        cli,
                        path: cwd + "/New Project/layout"
                    ) {
                        try AppsOCIFixture.arm64Image($0)
                    }
                    #expect(!image.layers.isEmpty)
                }
                #expect(try await Self.builders(cli) == baseline)
                #expect(try await Self.containers(cli) == containers)
                try Self.checkPlugin(cli)
                // Repeated entry with no build also exercises existing exact plugin + absent-builder cleanup.
                try await AppsBuilderFixture.withBuilder(cli) {}
                #expect(try await Self.builders(cli) == baseline)
                try await Self.removeImage(cli)
            }
        }

        /** Promotion preserves cached A while a real B executable replaces the host context; a real Buildx refusal keeps its error. */
        @Test
        func `keeps promotion versions distinct and cleans its builder after a failed build`()
            async throws
        {
            try await Self.withSession { cli in
                let baseline = try await Self.builders(cli)
                let containers = try await Self.containers(cli)
                do {
                    try await AppsBuilderFixture.withBuilder(cli) {
                        let initialized = try await cli.run(
                            executable: "/usr/bin/env",
                            arguments: [
                                "wendy", "init", "--here", "--target", "wendyos", "--language",
                                "python", "--git-init", "no", "--assistant", "skip",
                                "--no-extra-entitlements",
                            ],
                            timeoutSeconds: 30
                        )
                        try initialized.requireSuccess()
                        // The live promotion fixture supplies these public settings before this setup path.
                        var project = try #require(
                            JSONSerialization.jsonObject(with: AppsProjectFixture.projectData(cli))
                                as? [String: Any]
                        )
                        project["env"] = [
                            "E2E_APP_ID": "owned-local-builder", "E2E_ATTEMPT": "",
                            "DISPLAY_UNIT": "fahrenheit",
                        ]
                        try AppsFixtureFiles.withRoot(cli) { files in
                            try files.write(
                                JSONSerialization.data(withJSONObject: project),
                                to: "wendy.json"
                            )
                        }
                        try AppsBuilderFixture.copySmallSource(cli)
                        try AppsProjectFixture.configurePromotion(
                            cli,
                            attempt: try #require(cli.env["WENDY_BUILDX_BUILDER"])
                        )
                        try AppsProjectFixture.bakeCachedVersionA(cli)
                        try await AppsBuilderFixture.compileSmallServer(cli)
                        try await Self.createBuilder(cli)
                        try await Self.build(cli, directory: ".")
                        #expect(try await Self.version(cli) == "1.0.0")
                        let cached = try AppsFixtureFiles.withRoot(cli) {
                            try AppsOCIFixture.digest($0, path: "server")
                        }
                        try AppsProjectFixture.editSourceToVersionB(cli)
                        try await AppsBuilderFixture.compileSmallServer(cli)
                        let changed = try AppsFixtureFiles.withRoot(cli) {
                            try AppsOCIFixture.digest($0, path: "server")
                        }
                        #expect(cached != changed)
                        // Build a separate B tag; retained A is queried again independently below.
                        try await Self.build(cli, directory: ".", suffix: "-b", export: false)
                        #expect(try await Self.version(cli, suffix: "-b") == "2.0.0")
                        #expect(try await Self.version(cli) == "1.0.0")
                        try AppsFixtureFiles.withRoot(cli) { files in
                            try files.write(
                                Data("FROM scratch\nNOT_A_DOCKER_INSTRUCTION true\n".utf8),
                                to: "Dockerfile"
                            )
                        }
                        try await Self.build(cli, directory: ".", suffix: "-invalid", export: false)
                    }
                    Issue.record("An invalid Dockerfile unexpectedly built")
                } catch let failure as AppsSmallLayoutFixture.CommandFailure {
                    #expect(failure.code != 0)
                    #expect(failure.command.contains("buildx build"))
                    #expect(failure.stderr.lowercased().contains("unknown instruction"))
                }
                #expect(try await Self.builders(cli) == baseline)
                #expect(try await Self.containers(cli) == containers)
                #expect(try await Self.version(cli) == "1.0.0")
                try await Self.removeImage(cli)
                try await Self.removeImage(cli, suffix: "-b")
            }
        }

        /** Real unsafe config/plugin/workspace paths are refused without following or replacing them. */
        @Test
        func `refuses foreign plugins and unsafe workspace destinations`() async throws {
            try await Self.withSession { cli in
                let baseline = try await Self.builders(cli)
                try await AppsBuilderFixture.withBuilder(cli) {}
                let config = try #require(cli.env["DOCKER_CONFIG"])
                let removedPlugin = try await cli.run(
                    executable: "/bin/rm",
                    arguments: [config + "/cli-plugins/docker-buildx"],
                    timeoutSeconds: 180
                )
                try removedPlugin.requireSuccess()
                try AppsFixtureFiles.withDirectory(cli, path: config + "/cli-plugins") {
                    try $0.requireSymbolicLink("docker-buildx", to: "/usr/bin/false")
                }
                await #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                    try await AppsBuilderFixture.withBuilder(cli) {
                        Issue.record("Invalid plugin must prevent the body")
                    }
                }
                #expect(
                    try FileManager.default.destinationOfSymbolicLink(
                        atPath: config + "/cli-plugins/docker-buildx"
                    ) == "/usr/bin/false"
                )
                try AppsFixtureFiles.withRoot(cli) { files in
                    try files.makeDirectory("Unsafe Project", allowExisting: false)
                    try files.write(Data("control".utf8), to: "Unsafe Project/main.go")
                }
                let unsafeFIFO = try await cli.run(
                    executable: "/usr/bin/mkfifo",
                    arguments: ["Unsafe Project/Dockerfile"],
                    timeoutSeconds: 180
                )
                try unsafeFIFO.requireSuccess()
                #expect(throws: AppsFixtureFiles.Failure.notRegular) {
                    try AppsBuilderFixture.copySmallSource(cli, directory: "Unsafe Project")
                }
                let retained = try AppsFixtureFiles.withRoot(cli) {
                    try $0.read("Unsafe Project/main.go")
                }
                #expect(String(decoding: retained, as: UTF8.self) == "control")
                #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                    try AppsBuilderFixture.copySmallSource(cli, directory: "../foreign")
                }
                try AppsFixtureFiles.withRoot(cli) { files in
                    try files.makeDirectory("untouched-control", allowExisting: false)
                    try files.makeDirectory("plugin-control", allowExisting: false)
                    try files.write(Data("retained".utf8), to: "untouched-control/marker")
                }
                // Retain the original relative-link input. The plugin-link
                // helper deliberately accepts only absolute tool references.
                let alias = try await cli.run(
                    executable: "/bin/ln",
                    arguments: ["-s", "untouched-control", "alias-config"],
                    timeoutSeconds: 180
                )
                try alias.requireSuccess()
                let pluginFIFO = try await cli.run(
                    executable: "/usr/bin/mkfifo",
                    arguments: ["plugin-control/docker-buildx"],
                    timeoutSeconds: 180
                )
                try pluginFIFO.requireSuccess()
                try AppsFixtureFiles.withRoot(cli) { files in
                    #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                        try files.makeDirectory("alias-config")
                    }
                    #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                        try files.requireSymbolicLink(
                            "plugin-control/docker-buildx",
                            to: "/usr/bin/false"
                        )
                    }
                    let marker = try files.read("untouched-control/marker")
                    #expect(String(decoding: marker, as: UTF8.self) == "retained")
                }
                // Restore only the test-owned wrong link before the final normal Docker observation.
                let removedWrongPlugin = try await cli.run(
                    executable: "/bin/rm",
                    arguments: [config + "/cli-plugins/docker-buildx"],
                    timeoutSeconds: 180
                )
                try removedWrongPlugin.requireSuccess()
                try await AppsBuilderFixture.withBuilder(cli) {}
                #expect(try await Self.builders(cli) == baseline)
            }
        }

        private static func withSession(
            filePath: String = #filePath,
            function: String = #function,
            line: Int = #line,
            _ body: @Sendable (WendyE2ESession) async throws -> Void
        ) async throws {
            let recorder = try WendyE2ERecorder(filePath: filePath, function: function, line: line)
            try await CLIAndAgentScenario().run(
                authenticated: false,
                filePath: filePath,
                function: function,
                line: line
            ) { cli, _ in
                let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
                try ready.requireSuccess()
                let publicEnvironment = try AppsSmallLayoutFixture.environment(cli)
                var environment = cli.env.merging(publicEnvironment) { _, value in value }
                environment["WENDY_BUILDX_BUILDER"] = "e2e-apps-" + UUID().uuidString.lowercased()
                let session = try await WendyE2ESession.begin(
                    for: cli.machine,
                    workingDirectory: cli.workingDirectory,
                    env: environment,
                    recorder: recorder
                )
                var primary: (any Error)?
                do { try await body(session) } catch { primary = error }
                do {
                    try await Task.detached { try await cleanupControls(session) }.value
                } catch {
                    throw AppsBuilderFixture.CleanupFailure(primary: primary, cleanup: error)
                }
                try await session.end()
                if let primary { throw primary }
            }
        }

        private static func builders(_ cli: WendyE2ESession) async throws -> [String] {
            try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                ["buildx", "ls", "--format", "{{.Name}}"]
            )
            .split(whereSeparator: \.isNewline).map(String.init).sorted()
        }

        private static func containers(_ cli: WendyE2ESession) async throws -> [String] {
            try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                ["ps", "--all", "--no-trunc", "--format", "{{.ID}}"]
            )
            .split(whereSeparator: \.isNewline).map(String.init).sorted()
        }

        private static func createBuilder(_ cli: WendyE2ESession) async throws {
            let name = try #require(cli.env["WENDY_BUILDX_BUILDER"]) + "-oci"
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                ["buildx", "create", "--name", name, "--driver", "docker-container"]
            )
        }

        private static func build(
            _ cli: WendyE2ESession,
            directory: String,
            suffix: String = "",
            export: Bool = true
        ) async throws {
            let name = try #require(cli.env["WENDY_BUILDX_BUILDER"]) + "-oci"
            let cwd = try #require(cli.workingDirectory)
            let path = URL(fileURLWithPath: cwd).appendingPathComponent(directory)
                .standardizedFileURL.path
            var arguments = [
                "buildx", "build", "--builder", name, "--platform", "linux/arm64", "--network",
                "none",
                "--provenance=false", "--sbom=false", "--build-arg", "APP_VERSION=1.0.0",
                "--build-arg", "SOURCE_DATE_EPOCH=0",
                "--tag", try tag(cli) + suffix, "--output", "type=docker",
            ]
            if export { arguments += ["--output", "type=oci,dest=\(path)/layout,tar=false"] }
            arguments += ["--file", path + "/Dockerfile", path]
            _ = try await AppsSmallLayoutFixture.tool(cli, "docker", arguments, seconds: 180)
        }

        private static func tag(_ cli: WendyE2ESession) throws -> String {
            "localhost/wendy-e2e-builder:" + (try #require(cli.env["WENDY_BUILDX_BUILDER"]))
        }

        private static func version(
            _ cli: WendyE2ESession,
            suffix: String = ""
        ) async throws -> String {
            try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                [
                    "run", "--rm", "--name",
                    "e2e-builder-version-" + UUID().uuidString.lowercased(),
                    "--label",
                    "sh.wendy.e2e.builder=" + (try #require(cli.env["WENDY_BUILDX_BUILDER"])),
                    try tag(cli) + suffix, "--version",
                ]
            )
        }

        private static func removeImage(_ cli: WendyE2ESession, suffix: String = "") async throws {
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                ["image", "rm", try tag(cli) + suffix]
            )
        }

        private static func cleanupControls(_ cli: WendyE2ESession) async throws {
            let base = try #require(cli.env["WENDY_BUILDX_BUILDER"])
            let ownedContainers = try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                [
                    "ps", "--all", "--filter",
                    "label=sh.wendy.e2e.builder=" + base, "--format", "{{.ID}}",
                ]
            )
            .split(whereSeparator: \.isNewline).map(String.init)
            if !ownedContainers.isEmpty {
                _ = try await AppsSmallLayoutFixture.tool(
                    cli,
                    "docker",
                    ["rm", "--force"] + ownedContainers
                )
            }
            let ownedImages = try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                [
                    "image", "ls", "--filter",
                    "reference=" + (try tag(cli)) + "*", "--format", "{{.Repository}}:{{.Tag}}",
                ]
            )
            .split(whereSeparator: \.isNewline).map(String.init)
            if !ownedImages.isEmpty {
                _ = try await AppsSmallLayoutFixture.tool(
                    cli,
                    "docker",
                    ["image", "rm"] + ownedImages
                )
            }
            if try await builders(cli).contains(base + "-oci") {
                _ = try await AppsSmallLayoutFixture.tool(
                    cli,
                    "docker",
                    ["buildx", "rm", base + "-oci"]
                )
            }
        }

        private static func checkPlugin(_ cli: WendyE2ESession) throws {
            let config = try #require(cli.env["DOCKER_CONFIG"])
            let plugins = try AppsDeploymentFixture.setting("WENDY_E2E_APPS_DOCKER_PLUGIN_DIR")
            #expect(
                try FileManager.default.destinationOfSymbolicLink(
                    atPath: config + "/cli-plugins/docker-buildx"
                ) == plugins + "/docker-buildx"
            )
            let json = try AppsFixtureFiles.withDirectory(cli, path: config) {
                try $0.read("config.json")
            }
            struct Config: Decodable { let cliPluginsExtraDirs: [String] }
            #expect(
                try JSONDecoder().decode(Config.self, from: json).cliPluginsExtraDirs == [plugins]
            )
        }
    }
#endif
