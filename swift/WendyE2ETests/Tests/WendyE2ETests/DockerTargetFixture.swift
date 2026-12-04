import Foundation
import Testing
import WendyE2ETesting

/// A finite local-provider run and an unrelated, independently probed HTTP server.
actor DockerTargetFixture {
    static var enabled: Bool { StagefileLLBFixture.enabled }
    private var project: DockerTargetProject?
    private var baselineTags: [String: String] = [:]
    private var baselineImages = Set<String>()
    private var images = Set<String>()
    private var armed = false
    private var inputs: [DockerTargetProject.File] = []
    private var sentinel: DockerTargetContract.Sentinel?
    private var sentinelID: String?
    private var first: (container: String, image: String)?

    nonisolated var scenario: CLIAndAgentScenario {
        CLIAndAgentScenario(
            before: { cli, _ in try await self.prepare(cli) },
            after: { cli, _ in try await self.cleanup(cli) }
        )
    }

    private func prepare(_ cli: WendyE2ESession) async throws {
        guard Self.enabled, let expectedRoot = StagefileLLBFixture.dockerRoot,
            expectedRoot.hasPrefix("/"),
            let home = cli.env["HOME"], let work = cli.workingDirectory, work == home + "/work"
        else {
            throw AppTerminalError(
                "Expected serial Linux per-test HOME/work and absolute private Docker root"
            )
        }
        let env = ProcessInfo.processInfo.environment.merging(cli.env) { _, override in override }
        for key in [
            "WENDY_AGENT_SOCKET", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "BUILDX_CONFIG",
            "BUILDX_BUILDER", "BUILDKIT_HOST", "WENDY_BUILDX_BUILDER", "WENDY_STAGEFILE_BACKEND",
        ] {
            guard (env[key] ?? "").isEmpty else { throw AppTerminalError("Unset ambient " + key) }
        }
        let namespaces = try ["self", "1"].map {
            try FileManager.default.destinationOfSymbolicLink(atPath: "/proc/" + $0 + "/ns/mnt")
        }
        guard
            namespaces.allSatisfy({
                $0.range(of: #"^mnt:\[[1-9][0-9]*\]$"#, options: .regularExpression) != nil
            }),
            namespaces[0] != namespaces[1]
        else { throw AppTerminalError("Expected a distinct private mount namespace") }

        try await cli.sh(":")  // Materialize the scenario sandbox before opening it locally.
        let p = try DockerTargetProject(work: URL(fileURLWithPath: work))
        project = p
        try p.populate()
        guard
            try await output(cli, ["info", "--format", "{{.DockerRootDir}}"]).trimmingCharacters(
                in: .newlines
            ) == expectedRoot
        else { throw AppTerminalError("Unexpected Docker daemon root") }
        baselineTags = try await tags(cli)
        baselineImages = try await lines(cli, ["image", "ls", "-aq", "--no-trunc"])
        let names = try await lines(cli, ["ps", "-a", "--format", "{{.Names}}"])
        guard baselineTags[p.app + ":latest"] == nil,
            names.isDisjoint(with: [p.app, p.app + "-sentinel"])
        else { throw AppTerminalError("Generated Docker resource name already in use") }
        let base: DockerTargetContract.Image = try await inspect(
            cli,
            "image",
            DockerTargetContract.base
        )
        guard base.Os == "linux", base.Architecture == "arm64", !base.RootFS.Layers.isEmpty
        else { throw AppTerminalError("Preload the locked ARM64 Python image") }
        inputs = try p.inputs()
        armed = true
        // Python here is the HTTP workload inside the sentinel container.
        let server = """
            from http.server import BaseHTTPRequestHandler, HTTPServer
            import json
            class H(BaseHTTPRequestHandler):
                def do_GET(self):
                    body = json.dumps({"sentinel": "\(p.app)"}).encode()
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(body)
            HTTPServer(("127.0.0.1", 8080), H).serve_forever()
            """
        sentinelID = try await output(
            cli,
            [
                "run", "-d", "--pull=never", "--network=none", "--read-only",
                "--name", p.app + "-sentinel", "--label", DockerTargetContract.label + "=" + p.app,
                "--entrypoint", "python3", DockerTargetContract.base, "-u", "-c", server,
            ]
        ).trimmingCharacters(in: .newlines)
        sentinel = try await observeSentinel(cli, p)
    }

    func run(_ cli: WendyE2ESession, revision: String) async throws {
        let p = try #require(project)
        try p.checkRoot()
        _ = try p.inputs()
        let result = try await cli.run(
            executable: "/usr/bin/env",
            arguments: p.environment
                + [
                    "/bin/sh", "-c", #"cd "$1" && exec wendy run --device docker"#, "wendy-docker",
                    p.project.path,
                ],
            timeoutSeconds: 240,
            requireUTF8: true
        )
        try result.requireSuccess()
        try DockerTargetContract.requireStreams(
            stdout: result.stdout,
            stderr: result.stderr,
            app: p.app,
            revision: revision,
            cli: true
        )
        guard try p.inputs() == inputs else {
            throw AppTerminalError("Run modified unrelated project inputs")
        }
        let image: DockerTargetContract.Image = try await inspect(cli, "image", p.app + ":latest")
        let base: DockerTargetContract.Image = try await inspect(
            cli,
            "image",
            DockerTargetContract.base
        )
        try image.requireTarget(app: p.app, base: base)
        images.insert(image.Id)
        let container: DockerTargetContract.Container = try await inspect(cli, "container", p.app)
        try container.requireFinished(app: p.app, imageID: image.Id)
        let copy = p.root.appendingPathComponent(revision + "-from-container.py")
        _ = try await output(cli, ["cp", container.Id + ":/app/main.py", copy.path])
        let expected = DockerTargetContract.source(app: p.app, revision: revision)
        guard try p.read(copy).contents == expected,
            try p.read(p.project.appendingPathComponent("main.py")).contents == expected
        else {
            throw AppTerminalError(
                "Stopped container source differs from the expected project revision"
            )
        }
        let logs = try await docker(cli, ["logs", container.Id])
        try logs.requireSuccess()
        try DockerTargetContract.requireStreams(
            stdout: logs.stdout,
            stderr: logs.stderr,
            app: p.app,
            revision: revision,
            cli: false
        )
        guard try await observeSentinel(cli, p) == sentinel else {
            throw AppTerminalError("Sentinel identity or process changed")
        }
        if revision == "first" {
            first = (container.Id, image.Id)
        } else {
            let previous = try #require(first)
            let existing = try await lines(cli, ["ps", "-aq", "--no-trunc"])
            guard revision == "second" else { throw AppTerminalError("Unexpected revision") }
            try DockerTargetContract.requireReplacement(
                oldContainer: previous.container,
                oldImage: previous.image,
                container: container.Id,
                image: image.Id,
                existing: existing
            )
        }
    }

    func editSource(_ cli: WendyE2ESession) throws {
        try #require(project).edit(expectedInputs: inputs)
    }

    private func observeSentinel(
        _ cli: WendyE2ESession,
        _ p: DockerTargetProject
    ) async throws -> DockerTargetContract.Sentinel {
        let name = p.app + "-sentinel"
        let raw = Data(try await output(cli, ["container", "inspect", name]).utf8)
        let value: DockerTargetContract.Container = try Self.one(raw)
        try value.requireOwner(app: p.app, name: name)
        guard value.Id == sentinelID, value.State.Running,
            let json = try JSONSerialization.jsonObject(with: raw) as? [[String: Any]],
            let state = json.first?["State"] as? [String: Any]
        else { throw AppTerminalError("Sentinel was replaced or stopped") }
        let deadline = ContinuousClock.now.advanced(by: .seconds(15))
        while true {
            let response = try await docker(
                cli,
                [
                    "exec", value.Id, "python3", "-c",
                    "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8080',timeout=2).read().decode())",
                ],
                timeout: 5
            )
            if response.status.isSuccess {
                guard
                    try JSONDecoder().decode(
                        [String: String].self,
                        from: Data(response.stdout.utf8)
                    ) == ["sentinel": p.app]
                else { throw AppTerminalError("Wrong sentinel HTTP payload") }
                break
            }
            guard ContinuousClock.now < deadline else {
                throw AppTerminalError("Sentinel HTTP timeout: " + response.stderr)
            }
            try await Task.sleep(for: .milliseconds(150))
        }
        return try DockerTargetContract.Sentinel(id: value.Id, image: value.Image, state: state)
    }

    private func docker(
        _ cli: WendyE2ESession,
        _ args: [String],
        timeout: Int = 30
    ) async throws -> WendyE2EShellResult {
        let p = try #require(project)
        try p.checkRoot()
        return try await cli.run(
            executable: "/usr/bin/env",
            arguments: p.environment + ["docker"] + args,
            timeoutSeconds: timeout,
            requireUTF8: true
        )
    }

    private func output(_ cli: WendyE2ESession, _ args: [String]) async throws -> String {
        let result = try await docker(cli, args)
        try result.requireSuccess()
        return result.stdout
    }

    private func lines(_ cli: WendyE2ESession, _ args: [String]) async throws -> Set<String> {
        Set(try await output(cli, args).split(separator: "\n").map(String.init))
    }

    private static func one<T: Decodable>(_ data: Data) throws -> T {
        let values = try JSONDecoder().decode([T].self, from: data)
        guard values.count == 1 else {
            throw AppTerminalError("Expected exactly one Docker inspect result")
        }
        return values[0]
    }

    private func inspect<T: Decodable>(
        _ cli: WendyE2ESession,
        _ kind: String,
        _ ref: String
    ) async throws -> T {
        try Self.one(Data(try await output(cli, [kind, "inspect", ref]).utf8))
    }

    private func tags(_ cli: WendyE2ESession) async throws -> [String: String] {
        let rows = try await lines(
            cli,
            ["image", "ls", "--no-trunc", "--format", "{{.Repository}}:{{.Tag}} {{.ID}}"]
        )
        var result: [String: String] = [:]
        for row in rows {
            let parts = row.split(separator: " ")
            guard parts.count == 2 else {
                throw AppTerminalError("Malformed Docker image inventory")
            }
            if parts[0] != "<none>:<none>" { result[String(parts[0])] = String(parts[1]) }
        }
        return result
    }

    private func cleanup(_ cli: WendyE2ESession) async throws {
        guard let p = project else { return }
        try p.checkRoot()
        if armed {
            var failures = [String]()
            for name in [p.app, p.app + "-sentinel"] {
                do {
                    if try await lines(cli, ["ps", "-a", "--format", "{{.Names}}"]).contains(name) {
                        let value: DockerTargetContract.Container = try await inspect(
                            cli,
                            "container",
                            name
                        )
                        try value.requireOwner(app: p.app, name: name)
                        if name != p.app, let sentinelID, value.Id != sentinelID {
                            throw AppTerminalError("Refusing replaced sentinel")
                        }
                        _ = try await output(cli, ["rm", "-f", value.Id])
                    }
                } catch { failures.append(String(describing: error)) }
            }
            let tag = p.app + ":latest"
            do {
                if try await tags(cli)[tag] != nil {
                    let value: DockerTargetContract.Image = try await inspect(cli, "image", tag)
                    guard value.Config.Labels?[DockerTargetContract.label] == p.app else {
                        throw AppTerminalError("Refusing foreign image")
                    }
                    images.insert(value.Id)
                    _ = try await output(cli, ["image", "rm", tag])
                }
            } catch { failures.append(String(describing: error)) }
            let owned = images.subtracting(baselineImages)
            for image in owned {
                do {
                    if try await lines(cli, ["image", "ls", "-aq", "--no-trunc"]).contains(image) {
                        _ = try await output(cli, ["image", "rm", image])
                    }
                } catch { failures.append(String(describing: error)) }
            }
            let after = try await tags(cli)
            let names = try await lines(cli, ["ps", "-a", "--format", "{{.Names}}"])
            let remainingImages = try await lines(cli, ["image", "ls", "-aq", "--no-trunc"])
            guard failures.isEmpty, baselineTags.allSatisfy({ after[$0.key] == $0.value }),
                after[tag] == nil,
                names.isDisjoint(with: [p.app, p.app + "-sentinel"]),
                remainingImages.isDisjoint(with: owned)
            else {
                throw AppTerminalError(
                    "Docker cleanup or baseline verification failed: "
                        + failures.joined(separator: "\n")
                )
            }
        }
        try p.remove()
        project = nil
    }
}
