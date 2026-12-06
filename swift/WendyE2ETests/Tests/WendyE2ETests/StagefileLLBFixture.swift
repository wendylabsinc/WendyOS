import Foundation
import Testing
import WendyE2ETesting

/// Build the documented API twice and keep both real revisions available for observation.
actor StagefileLLBFixture {
    static let dockerRoot = ProcessInfo.processInfo.environment["WENDY_E2E_LLB_DOCKER_ROOT"]
        .flatMap { $0.isEmpty ? nil : $0 }
    static var enabled: Bool {
        dockerRoot != nil && WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .linux
            && WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel
    }

    static let buildkit =
        "moby/buildkit@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c"
    static let label = "sh.wendy.e2e.llb-owner"
    static let marker = "worker reaches this service at http://api:8080 (via /etc/hosts)"
    static let example = CLIAndAgentScenario.repositoryRootDirectoryURL()
        .appendingPathComponent("Examples/IsolatedServices/api")

    var project: DockerTargetProject?
    var beforeTags = [String: String]()
    var beforeImages = Set<String>()
    var images = Set<String>()
    var containers = [String: String]()
    var armed = false
    private var inputs: [DockerTargetProject.File] = []
    private var source = Data()
    private var sentinel: DockerTargetContract.Sentinel?
    private var firstImage: String?

    nonisolated var scenario: CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, _ in try await self.prepare(cli) },
            after: { cli, _ in try await self.cleanup(cli) }
        )
    }

    private func prepare(_ cli: WendyE2ESession) async throws {
        let work = try await DockerTargetProject.checkedWork(cli)
        try Self.requireNoLegacyState(work)
        let p = try DockerTargetProject(work: work, kind: .llb)
        project = p
        try p.prepareDirectories()
        guard
            try await p.output(cli, ["info", "--format", "{{.DockerRootDir}}"]).trimmingCharacters(
                in: .newlines
            ) == Self.dockerRoot
        else {
            throw AppTerminalError("Unexpected private Docker engine")
        }
        let builder = p.app + "-oci"
        let node = "buildx_buildkit_" + builder + "0"
        beforeTags = try await p.tags(cli)
        beforeImages = try await p.lines(cli, ["image", "ls", "-aq", "--no-trunc"])
        let names = try await p.lines(cli, ["ps", "-a", "--format", "{{.Names}}"])
        let builders = try await p.lines(cli, ["buildx", "ls", "--format", "{{.Name}}"])
        let volumes = try await p.lines(cli, ["volume", "ls", "-q"])
        guard beforeTags[p.app + ":latest"] == nil, !builders.contains(builder),
            !volumes.contains(node + "_state"),
            names.isDisjoint(with: Self.names(p) + [node])
        else {
            throw AppTerminalError("A generated Docker resource already exists")
        }
        for reference in [DockerTargetContract.base, Self.buildkit] {
            let image: DockerTargetContract.Image = try await p.inspect(cli, "image", reference)
            guard image.Architecture == "arm64", image.Os == "linux" else {
                throw AppTerminalError("Preload the locked Linux ARM64 image " + reference)
            }
        }
        inputs = try Self.populate(p, example: Self.example)
        source = try p.read(p.project.appendingPathComponent("main.py")).contents
        armed = true
        _ = try await p.output(
            cli,
            [
                "buildx", "create", "--name", builder, "--driver", "docker-container",
                "--driver-opt", "network=host", "--driver-opt", "image=" + Self.buildkit,
            ]
        )
        let id = try await start(
            cli,
            p,
            suffix: "sentinel",
            image: DockerTargetContract.base,
            options: ["--entrypoint", "python3"],
            arguments: ["-u", "-c", p.sentinelServer]
        )
        sentinel = try await p.observeSentinel(cli, id: id, label: Self.label)
    }

    static func names(_ p: DockerTargetProject) -> [String] {
        ["first", "second", "sentinel", "probe"].map { p.app + "-" + $0 }
    }

    static func requireNoLegacyState(_ work: URL) throws {
        // Directory listing also detects a dangling symlink. Never open a previous driver's state file.
        guard
            !(try FileManager.default.contentsOfDirectory(atPath: work.path)).contains(
                "llb-state.json"
            )
        else {
            throw AppTerminalError("Pre-existing LLB fixture state")
        }
    }

    static let inputNames = ["build.stagefile.yaml", "build.stagefile.lock.yaml", "wendy.json"]

    static func populate(
        _ p: DockerTargetProject,
        example: URL
    ) throws -> [DockerTargetProject.File] {
        try p.checkRoot()
        for name in inputNames.prefix(2) + ["main.py"] {
            try FileManager.default.copyItem(
                at: example.appendingPathComponent(name),
                to: p.project.appendingPathComponent(name)
            )
        }
        let path = p.project.appendingPathComponent("main.py")
        try FileManager.default.setAttributes([.posixPermissions: 0o644], ofItemAtPath: path.path)
        let manifest: [String: Any] = [
            "appId": p.app, "version": "1.0.0", "platform": "linux/arm64", "language": "python",
            "entitlements": [["type": "network"]],
        ]
        try JSONSerialization.data(withJSONObject: manifest, options: [.sortedKeys]).write(
            to: p.project.appendingPathComponent("wendy.json"),
            options: .withoutOverwriting
        )
        let inputs = try inputNames.map { try p.read(p.project.appendingPathComponent($0)) }
        let lock = String(decoding: inputs[1].contents, as: UTF8.self)
        let base = DockerTargetContract.base.components(separatedBy: "@")
        let locks = lock.components(separatedBy: "\n").map {
            $0.trimmingCharacters(in: .whitespaces)
        }.filter { $0.hasPrefix(base[0] + ":") }
        guard locks == [base[0] + ": " + base[1]] else {
            throw AppTerminalError("Committed Stagefile lock differs from the preloaded base")
        }
        _ = try revised(try p.read(path).contents, app: p.app)
        return inputs
    }

    static func revised(_ source: Data, app: String) throws -> Data {
        guard let text = String(data: source, encoding: .utf8),
            text.components(separatedBy: marker).count == 2
        else {
            throw AppTerminalError("Expected the documented source edit exactly once")
        }
        return Data(text.replacingOccurrences(of: marker, with: app + " revised payload").utf8)
    }

    static func requireInputs(
        _ p: DockerTargetProject,
        inputs: [DockerTargetProject.File],
        source: Data
    ) throws {
        guard try inputNames.map({ try p.read(p.project.appendingPathComponent($0)) }) == inputs,
            try p.read(p.project.appendingPathComponent("main.py"))
                == DockerTargetProject.File(contents: source, mode: 0o644)
        else { throw AppTerminalError("Stagefile inputs or public non-root source changed") }
    }

    func build(_ cli: WendyE2ESession) async throws {
        let p = try #require(project)
        try Self.requireInputs(p, inputs: inputs, source: source)
        let result = try await cli.run(
            executable: "/usr/bin/env",
            arguments: p.environment + [
                "/bin/sh", "-c",
                #"cd "$1" && exec wendy --device 127.0.0.1:1 build --builder docker --stagefile-backend llb"#,
                "stagefile", p.project.path,
            ],
            timeoutSeconds: 240,
            requireUTF8: true
        )
        try result.requireSuccess()
        let tag = p.app + ":latest"
        let loaded: DockerTargetContract.Image = try await p.inspect(cli, "image", tag)
        images.insert(loaded.Id)
        try #require((result.stdout + result.stderr).contains("Building Stagefile with direct LLB"))
    }

    func editSource(_ cli: WendyE2ESession) throws {
        let p = try #require(project)
        try Self.requireInputs(p, inputs: inputs, source: source)
        let new = try Self.revised(source, app: p.app)
        try AppsFixtureFiles.withDirectory(cli, path: p.project.path) {
            try $0.overwrite(new, to: "main.py")
        }
        source = new
        try Self.requireInputs(p, inputs: inputs, source: source)
    }

    private func start(
        _ cli: WendyE2ESession,
        _ p: DockerTargetProject,
        suffix: String,
        image: String,
        options: [String] = [],
        arguments: [String] = []
    ) async throws -> String {
        let name = p.app + "-" + suffix
        let id = try await p.output(
            cli,
            [
                "run", "-d", "--pull=never", "--network=none", "--read-only", "--name", name,
                "--label", Self.label + "=" + p.app, "--hostname", p.app, "--add-host",
                p.app + ":127.0.0.1", "--env", "WENDY_APP_ID=" + p.app, "--env",
                "WENDY_HOSTNAME=" + p.app,
            ] + options + [image] + arguments
        ).trimmingCharacters(in: .newlines)
        guard id.range(of: #"^[0-9a-f]{64}$"#, options: .regularExpression) != nil else {
            throw AppTerminalError("Missing original Docker container ID")
        }
        containers[name] = id
        return id
    }

    static func requirePayload(_ payload: [String: String], app: String, note: String) throws {
        let expected = [
            "service": "api", "wendy_app_id": app, "hostname": app, "ip": "127.0.0.1",
            "wendy_hostname": app, "note": note,
        ]
        guard expected.allSatisfy({ payload[$0.key] == $0.value }) else {
            throw AppTerminalError(
                "Wrong service identity or HTTP response: " + String(describing: payload)
            )
        }
    }

    static func requireImage(
        _ image: DockerTargetContract.Image,
        base: DockerTargetContract.Image,
        bytes: Data,
        source: Data
    ) throws {
        guard image.Os == "linux", image.Architecture == "arm64", image.Config.User == "65532",
            image.Config.Entrypoint == ["python3", "main.py"], (image.Config.Cmd ?? []).isEmpty,
            !base.RootFS.Layers.isEmpty, image.RootFS.Layers.starts(with: base.RootFS.Layers),
            bytes == source
        else {
            throw AppTerminalError(
                "Wrong image platform, non-root config, locked base layers or source bytes"
            )
        }
    }

    func assertImageAndHTTP(_ cli: WendyE2ESession, revision: String) async throws {
        let p = try #require(project)
        try Self.requireInputs(p, inputs: inputs, source: source)
        let tag = p.app + ":latest"
        let image: DockerTargetContract.Image = try await p.inspect(cli, "image", tag)
        let base: DockerTargetContract.Image = try await p.inspect(
            cli,
            "image",
            DockerTargetContract.base
        )
        try #require(images.contains(image.Id), "Built image tag was replaced before verification")
        let packaged = try await p.output(
            cli,
            [
                "run", "--rm", "--pull=never", "--network=none", "--name", p.app + "-probe",
                "--label", Self.label + "=" + p.app, "--entrypoint", "/bin/cat", image.Id,
                "main.py",
            ]
        )
        try Self.requireImage(image, base: base, bytes: Data(packaged.utf8), source: source)
        let id = try await start(cli, p, suffix: revision, image: image.Id)
        let server: DockerTargetContract.Container = try await p.inspect(cli, "container", id)
        try server.requireOwner(app: p.app, name: p.app + "-" + revision, label: Self.label)
        try #require(server.Image == image.Id && server.State.Running)
        let payload = try await p.http(cli, id: id)
        try Self.requirePayload(
            payload,
            app: p.app,
            note: revision == "first" ? Self.marker : p.app + " revised payload"
        )
        try #require(
            try await p.observeSentinel(cli, id: containers[p.app + "-sentinel"], label: Self.label)
                == sentinel
        )
        let digest = try AppsFixtureFiles.withDirectory(cli, path: p.project.path) {
            try $0.sha256("main.py", limit: Int64.max).hex
        }
        print(
            "Direct LLB \(revision), image \(image.Id), locked base \(base.Id), \(base.RootFS.Layers.count) base layers, main.py SHA-256 \(digest), HTTP container \(id)"
        )
        if revision == "first" {
            firstImage = image.Id
        } else {
            let original = try #require(firstImage)
            try #require(revision == "second" && image.Id != original)
            let first = try #require(containers[p.app + "-first"])
            try Self.requirePayload(try await p.http(cli, id: first), app: p.app, note: Self.marker)
        }
    }
}
