import Foundation
import Testing
import WendyE2ETesting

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
        let copy = try await FirstAppFixture.python(
            cli,
            """
            import json, pathlib, shutil, sys
            source, destination = map(pathlib.Path, sys.argv[1:])
            for name in ('app.py', 'requirements.txt', 'build.stagefile.yaml', 'build.stagefile.lock.yaml'):
                shutil.copy(source / name, destination / name)
            manifest = json.loads((source / 'wendy.json').read_bytes())
            assert manifest['appId'] == 'sh.wendy.examples.stagefile-getting-started'
            manifest['appId'] = destination.name
            (destination / 'wendy.json').write_text(json.dumps(manifest))
            """,
            arguments: [example.path, id]
        )
        try copy.requireSuccess()
        try await FirstAppFixture.validate(cli, path: id + "/wendy.json")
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

    private enum Phase: String { case initial, source, recipe }

    private struct Snapshot: Decodable {
        let deviceManifest, payload, runtimeConfig: String
        let layout: Layout?
    }

    private struct Layout: Decodable {
        let manifest, depsHash, appLayer, runtimeConfig: String
        let dependencies: [String]
    }

    private struct RuntimeIdentity: Decodable {
        let hasDeclaredHealthcheck: Bool
        let effectiveUID: Int
    }

    @discardableResult
    static func recordBuildFailureLog(_ cli: WendyE2ESession, stderr: String) async -> String? {
        let prefix = "  Build log: "
        let references = stderr.split(separator: "\n").filter { $0.hasPrefix(prefix) }
        guard !references.isEmpty else { return nil }  // The CLI can emit the log directly.
        guard references.count == 1, let reference = references.first else {
            Issue.record("Multiple build log paths in the failed deployment's stderr")
            return nil
        }
        do {
            let result = try await FirstAppFixture.python(
                cli,
                """
                import os, re, shutil, stat, sys
                tmp = os.environ['TMPDIR']
                parent, name = os.path.split(sys.argv[1])
                if parent != tmp or os.path.realpath(tmp) != tmp or not re.fullmatch(r'wendy-build-image-[0-9]+[.]log', name):
                    raise ValueError('expected an image build log in this CLI session temp directory')
                directory = os.open(tmp, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
                fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
                with os.fdopen(fd, 'rb') as log:
                    info = os.fstat(fd)
                    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.geteuid():
                        raise ValueError('expected an owned, single-link regular build log')
                    shutil.copyfileobj(log, sys.stdout.buffer)
                """,
                arguments: [String(reference.dropFirst(prefix.count))]
            )
            try result.requireSuccess()
            return result.stdout
        } catch {
            Issue.record(error, "Could not record the CLI-referenced Buildx log")
            return nil
        }
    }

    private func observeDeployment(
        _ cli: WendyE2ESession,
        phase: Phase,
        contract: NativeLayerContract
    ) async throws -> Snapshot {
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
        let script = Self.repository.appendingPathComponent(
            "swift/Scripts/E2ENativeLayerSnapshot.py"
        )
        let probe =
            "python3 -I \(LocalCLIAssertions.quote(script.path)) \(id) \(phase.rawValue) \(LocalCLIAssertions.quote(identity))"
        let command: String
        switch contract {
        case .deployedRuntime:
            let runtime = try await cli.sh(probe + " identity") { result in
                try result.requireSuccess()
                return try JSONDecoder().decode(
                    RuntimeIdentity.self,
                    from: Data(result.stdout.utf8)
                )
            }
            #expect(
                runtime.hasDeclaredHealthcheck,
                "The deployed image must retain the Stagefile healthcheck"
            )
            #expect(runtime.effectiveUID == 65532, "The app must run as the declared image user")
            command = probe
        case .layerReuse:
            command = probe + " reuse"
        }
        return try await cli.sh(command) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(Snapshot.self, from: Data(result.stdout.utf8))
        }
    }
}
