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
        let p = try DockerTargetProject(work: await DockerTargetProject.checkedWork(cli))
        project = p
        try p.populate()
        guard
            try await p.output(cli, ["info", "--format", "{{.DockerRootDir}}"]).trimmingCharacters(
                in: .newlines
            ) == StagefileLLBFixture.dockerRoot
        else { throw AppTerminalError("Unexpected Docker daemon root") }
        baselineTags = try await p.tags(cli)
        baselineImages = try await p.lines(cli, ["image", "ls", "-aq", "--no-trunc"])
        let names = try await p.lines(cli, ["ps", "-a", "--format", "{{.Names}}"])
        guard baselineTags[p.app + ":latest"] == nil,
            names.isDisjoint(with: [p.app, p.app + "-sentinel"])
        else { throw AppTerminalError("Generated Docker resource name already in use") }
        let base: DockerTargetContract.Image = try await p.inspect(
            cli,
            "image",
            DockerTargetContract.base
        )
        guard base.Os == "linux", base.Architecture == "arm64", !base.RootFS.Layers.isEmpty
        else { throw AppTerminalError("Preload the locked ARM64 Python image") }
        inputs = try p.inputs()
        armed = true
        // Python here is the HTTP workload inside the sentinel container.
        sentinelID = try await p.output(
            cli,
            [
                "run", "-d", "--pull=never", "--network=none", "--read-only",
                "--name", p.app + "-sentinel", "--label", DockerTargetContract.label + "=" + p.app,
                "--entrypoint", "python3", DockerTargetContract.base, "-u", "-c", p.sentinelServer,
            ]
        ).trimmingCharacters(in: .newlines)
        sentinel = try await p.observeSentinel(cli, id: sentinelID)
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
        let image: DockerTargetContract.Image = try await p.inspect(cli, "image", p.app + ":latest")
        let base: DockerTargetContract.Image = try await p.inspect(
            cli,
            "image",
            DockerTargetContract.base
        )
        try image.requireTarget(app: p.app, base: base)
        images.insert(image.Id)
        let container: DockerTargetContract.Container = try await p.inspect(cli, "container", p.app)
        try container.requireFinished(app: p.app, imageID: image.Id)
        let copy = p.root.appendingPathComponent(revision + "-from-container.py")
        _ = try await p.output(cli, ["cp", container.Id + ":/app/main.py", copy.path])
        let expected = DockerTargetContract.source(app: p.app, revision: revision)
        guard try p.read(copy).contents == expected,
            try p.read(p.project.appendingPathComponent("main.py")).contents == expected
        else {
            throw AppTerminalError(
                "Stopped container source differs from the expected project revision"
            )
        }
        let logs = try await p.docker(cli, ["logs", container.Id])
        try logs.requireSuccess()
        try DockerTargetContract.requireStreams(
            stdout: logs.stdout,
            stderr: logs.stderr,
            app: p.app,
            revision: revision,
            cli: false
        )
        guard try await p.observeSentinel(cli, id: sentinelID) == sentinel else {
            throw AppTerminalError("Sentinel identity or process changed")
        }
        if revision == "first" {
            first = (container.Id, image.Id)
        } else {
            let previous = try #require(first)
            let existing = try await p.lines(cli, ["ps", "-aq", "--no-trunc"])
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

    private func cleanup(_ cli: WendyE2ESession) async throws {
        guard let p = project else { return }
        try p.checkRoot()
        if armed {
            var failures = [String]()
            for name in [p.app, p.app + "-sentinel"] {
                do {
                    if try await p.lines(cli, ["ps", "-a", "--format", "{{.Names}}"]).contains(name)
                    {
                        let value: DockerTargetContract.Container = try await p.inspect(
                            cli,
                            "container",
                            name
                        )
                        try value.requireOwner(app: p.app, name: name)
                        if name != p.app, let sentinelID, value.Id != sentinelID {
                            throw AppTerminalError("Refusing replaced sentinel")
                        }
                        _ = try await p.output(cli, ["rm", "-f", value.Id])
                    }
                } catch { failures.append(String(describing: error)) }
            }
            let tag = p.app + ":latest"
            do {
                if try await p.tags(cli)[tag] != nil {
                    let value: DockerTargetContract.Image = try await p.inspect(cli, "image", tag)
                    guard value.Config.Labels?[DockerTargetContract.label] == p.app else {
                        throw AppTerminalError("Refusing foreign image")
                    }
                    images.insert(value.Id)
                    _ = try await p.output(cli, ["image", "rm", tag])
                }
            } catch { failures.append(String(describing: error)) }
            let owned = images.subtracting(baselineImages)
            for image in owned {
                do {
                    if try await p.lines(cli, ["image", "ls", "-aq", "--no-trunc"]).contains(image)
                    {
                        _ = try await p.output(cli, ["image", "rm", image])
                    }
                } catch { failures.append(String(describing: error)) }
            }
            let after = try await p.tags(cli)
            let names = try await p.lines(cli, ["ps", "-a", "--format", "{{.Names}}"])
            let remainingImages = try await p.lines(cli, ["image", "ls", "-aq", "--no-trunc"])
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
