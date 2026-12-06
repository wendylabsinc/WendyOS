import Foundation
import Testing
import WendyE2ETesting
import WendyE2EWorkspace

extension SourceBuildFixture {
    static let nativeDockerRoot = ProcessInfo.processInfo.environment[
        "WENDY_E2E_NATIVE_LAYER_DOCKER_ROOT"
    ]
    .flatMap { $0.isEmpty ? nil : $0 }

    private static let repository = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent()

    nonisolated func nativeLayerScenario() -> CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, agent in try await self.prepareNativeLayers(cli, agent: agent) },
            after: { cli, _ in try await self.cleanUp(cli) }
        )
    }

    func preparePrivateBuild(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        let root = try #require(Self.nativeDockerRoot)
        try await StagefileBuildFixture.requirePrivateDocker(cli, root: root)
        for key in ["WENDY_NATIVE_LAYERS", "WENDY_CHUNK_EXPORT", "WENDY_BUILDX_BUILDER"] {
            try #require((ProcessInfo.processInfo.environment[key] ?? "").isEmpty, "Unset \(key)")
        }
        try await prepare(cli, agent: agent)
        try await createProjectDirectories(cli)
    }

    private func prepareNativeLayers(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        try await preparePrivateBuild(cli, agent: agent)
        let example = Self.repository.appendingPathComponent("Examples/StagefileGettingStarted")
        let directory = try #require(cli.workingDirectory)
        try Self.copyTutorial(
            from: example,
            to: URL(fileURLWithPath: directory).appendingPathComponent(id)
        )
        try await FirstAppFixture.validate(cli, path: id + "/wendy.json")
    }

    static func copyTutorial(from example: URL, to project: URL) throws {
        let bytes = try Data(contentsOf: example.appendingPathComponent("wendy.json"))
        guard FixtureJSONSyntax.problem(in: bytes) == nil,
            var manifest = try JSONSerialization.jsonObject(with: bytes) as? [String: Any],
            manifest["appId"] as? String == "sh.wendy.examples.stagefile-getting-started"
        else { throw AppTerminalError("Expected the StagefileGettingStarted example manifest") }
        for name in [
            "app.py", "requirements.txt", "build.stagefile.yaml", "build.stagefile.lock.yaml",
        ] {
            try StagefileBuildFixture.copyInput(name, from: example, to: project)
        }
        manifest["appId"] = project.lastPathComponent
        try JSONSerialization.data(
            withJSONObject: manifest,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        .write(to: project.appendingPathComponent("wendy.json"), options: .withoutOverwriting)
    }

    enum NativeLayerContract { case deployedRuntime, layerReuse }

    func exerciseNativeLayers(_ cli: WendyE2ESession, contract: NativeLayerContract) async throws {
        let peer = try await startPeer(cli)
        let cold = try await observeDeployment(cli, phase: .initial, contract: contract)
        try await replaceOnce(
            cli,
            file: "app.py",
            original: "Hello from Stagefile",
            replacement: "Hello after an edit"
        )
        let warm = try await observeDeployment(cli, phase: .source, contract: contract)
        let original = try #require(cold.layout)
        let edited = try #require(warm.layout)
        try #require(
            original.depsHash == edited.depsHash && original.dependencies == edited.dependencies
        )
        try #require(original.runtimeConfig == edited.runtimeConfig)
        try #require(cold.runtimeConfig == warm.runtimeConfig)
        try #require(original.appLayer != edited.appLayer && original.manifest != edited.manifest)
        try #require(warm.payload != cold.payload && warm.deviceManifest != cold.deviceManifest)
        try await requirePeer(cli, processID: peer)

        let env = "    env:\n"
        try await replaceOnce(
            cli,
            file: "build.stagefile.yaml",
            original: env,
            replacement: env + "      LESSON_REVISION: \"2\"\n"
        )
        let rebuilt = try await observeDeployment(cli, phase: .recipe, contract: contract)
        try #require(rebuilt.runtimeConfig == warm.runtimeConfig)
        try #require(
            rebuilt.payload == warm.payload && rebuilt.deviceManifest != warm.deviceManifest
        )
        try await requirePeer(cli, processID: peer)
    }

    func exerciseTutorialSourceEdit(_ cli: WendyE2ESession) async throws {
        let peer = try await startPeer(cli)
        let example = Self.repository.appendingPathComponent("Examples/StagefileGettingStarted")
        func requirePinnedRecipe() async throws {
            for file in ["build.stagefile.yaml", "build.stagefile.lock.yaml"] {
                let pinned = LocalCLIAssertions.quote(example.appendingPathComponent(file).path)
                let project = LocalCLIAssertions.quote(id + "/" + file)
                try await cli.sh("cmp " + pinned + " " + project) { try $0.requireSuccess() }
            }
        }

        let cold = try await observeDeployment(cli, phase: .initial, contract: .layerReuse)
        let initialProcess = try await process(cli, app: id, port: port)
        try await requirePinnedRecipe()
        try await requirePeer(cli, processID: peer)

        try await replaceOnce(
            cli,
            file: "app.py",
            original: "Hello from Stagefile",
            replacement: "Hello after an edit"
        )
        let warm = try await observeDeployment(cli, phase: .source, contract: .layerReuse)
        let editedProcess = try await process(cli, app: id, port: port)
        try #require(editedProcess != initialProcess)
        let initial = try #require(cold.layout)
        let edited = try #require(warm.layout)
        try #require(
            initial.depsHash == edited.depsHash && initial.dependencies == edited.dependencies
        )
        try #require(initial.appLayer != edited.appLayer && initial.manifest != edited.manifest)
        try #require(cold.payload != warm.payload && cold.deviceManifest != warm.deviceManifest)
        try #require(
            initial.runtimeConfig == edited.runtimeConfig
                && cold.runtimeConfig == warm.runtimeConfig
        )
        try await requirePinnedRecipe()
        try await requirePeer(cli, processID: peer)
    }

    private func replaceOnce(
        _ cli: WendyE2ESession,
        file: String,
        original: String,
        replacement: String
    ) async throws {
        let path = id + "/" + file
        let input = try await LocalCLIAssertions.read(cli, path: path)
        try #require(input.components(separatedBy: original).count == 2)
        try await LocalCLIAssertions.write(
            cli,
            path: path,
            text: input.replacingOccurrences(of: original, with: replacement)
        )
    }

    @discardableResult
    static func recordBuildFailureLog(_ cli: WendyE2ESession, stderr: String) async -> String? {
        #if os(macOS) || os(Linux)
            let prefix = "  Build log: "
            let references = stderr.split(separator: "\n").filter { $0.hasPrefix(prefix) }
            guard !references.isEmpty else { return nil }  // The CLI can emit the log directly.
            guard references.count == 1, let reference = references.first else {
                Issue.record("Multiple build log paths in the failed deployment's stderr")
                return nil
            }
            do {
                let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
                let result = try await cli.run(
                    executable: tool.path,
                    arguments: ["_build-failure-log", String(reference.dropFirst(prefix.count))],
                    timeoutSeconds: 30
                )
                try result.requireSuccess()
                return result.stdout
            } catch {
                Issue.record(error, "Could not record the CLI-referenced Buildx log")
                return nil
            }
        #else
            return nil
        #endif
    }

    private func observeDeployment(
        _ cli: WendyE2ESession,
        phase: NativeTutorialDeployment.Phase,
        contract: NativeLayerContract
    ) async throws -> NativeTutorialDeployment.Snapshot {
        let (url, log) = try await runReady(
            cli,
            app: id,
            port: port,
            recordBuildFailureLog: contract == .layerReuse && phase == .recipe
        )
        let native = "App layer(s) rebuilt natively (deps unchanged; container builder skipped)"
        try #require(log.contains(native) == (phase == .source))
        try #require(
            log.contains("Building image (OCI layout) for linux/arm64") == (phase != .source)
        )
        let message = phase == .initial ? "Hello from Stagefile" : "Hello after an edit"
        for (path, body) in [
            ("/", "{\"message\":\"\(message)\"}\n"), ("/health", "{\"status\":\"ok\"}\n"),
        ] {
            try await cli.sh(
                "curl --silent --show-error --fail --noproxy '*' --max-time 4 \(LocalCLIAssertions.quote(url + path))"
            ) { result in
                try result.requireSuccess()
                try #require(result.stdout.utf8.elementsEqual(body.utf8))
            }
        }
        let apps = try await inventory(cli).filter { $0.name == id }
        try #require(
            apps.count == 1 && apps[0].version == "1.0.0" && apps[0].runningState == "RUNNING"
                && apps[0].httpPort == port
        )
        let identity = try await process(cli, app: id, port: port)
        let observer = NativeTutorialDeployment(
            cli: cli,
            app: id,
            example: Self.repository.appendingPathComponent("Examples/StagefileGettingStarted")
        )
        return try await observer.observe(phase: phase, identity: identity, contract: contract)
    }
}
