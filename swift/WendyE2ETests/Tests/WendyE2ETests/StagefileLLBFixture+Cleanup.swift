import Foundation
import WendyE2ETesting

extension StagefileLLBFixture {
    func cleanup(_ cli: WendyE2ESession) async throws {
        guard let p = project else {
            if cli.machine.isLocal, let work = cli.workingDirectory, let home = cli.env["HOME"],
                work == home + "/work", FileManager.default.fileExists(atPath: work)
            {
                try Self.requireNoLegacyState(URL(fileURLWithPath: work))
            }
            return
        }
        try p.checkRoot()
        if armed {
            var failures = [String]()
            for name in Self.names(p) {
                do {
                    if try await p.lines(cli, ["ps", "-a", "--format", "{{.Names}}"]).contains(name)
                    {
                        let found: DockerTargetContract.Container = try await p.inspect(
                            cli,
                            "container",
                            name
                        )
                        try found.requireOwner(app: p.app, name: name, label: Self.label)
                        if let original = containers[name], original != found.Id {
                            throw AppTerminalError("Refusing replaced container " + name)
                        }
                        _ = try await p.output(cli, ["rm", "-f", found.Id])
                    }
                } catch { failures.append(String(describing: error)) }
            }

            let builder = p.app + "-oci"
            let node = "buildx_buildkit_" + builder + "0"
            let volume = node + "_state"
            do {
                if try await p.lines(cli, ["buildx", "ls", "--format", "{{.Name}}"]).contains(
                    builder
                ) {
                    _ = try await p.output(cli, ["buildx", "rm", builder])
                }
            } catch { failures.append(String(describing: error)) }
            do {
                if try await p.lines(cli, ["ps", "-a", "--format", "{{.Names}}"]).contains(node) {
                    let child: DockerTargetContract.Container = try await p.inspect(
                        cli,
                        "container",
                        node
                    )
                    guard child.Name == "/" + node, child.Config.Image == Self.buildkit else {
                        throw AppTerminalError("Refusing foreign BuildKit node")
                    }
                    _ = try await p.output(cli, ["rm", "-f", child.Id])
                }
            } catch { failures.append(String(describing: error)) }
            do {
                if try await p.lines(cli, ["volume", "ls", "-q"]).contains(volume) {
                    _ = try await p.output(cli, ["volume", "rm", volume])
                }
            } catch { failures.append(String(describing: error)) }
            let tag = p.app + ":latest"
            do {
                if let current = try await p.tags(cli)[tag] {
                    guard images.contains(current) else {
                        throw AppTerminalError("Refusing unverified LLB image " + current)
                    }
                    _ = try await p.output(cli, ["image", "rm", tag])
                }
            } catch { failures.append(String(describing: error)) }
            let owned = images.subtracting(beforeImages)
            for image in owned {
                do {
                    if try await p.lines(cli, ["image", "ls", "-aq", "--no-trunc"]).contains(image)
                    {
                        _ = try await p.output(cli, ["image", "rm", image])
                    }
                } catch { failures.append(String(describing: error)) }
            }
            let tags = try await p.tags(cli)
            let names = try await p.lines(cli, ["ps", "-a", "--format", "{{.Names}}"])
            let builders = try await p.lines(cli, ["buildx", "ls", "--format", "{{.Name}}"])
            let volumes = try await p.lines(cli, ["volume", "ls", "-q"])
            let remaining = try await p.lines(cli, ["image", "ls", "-aq", "--no-trunc"])
            guard failures.isEmpty, beforeTags.allSatisfy({ tags[$0.key] == $0.value }),
                names.isDisjoint(with: Self.names(p) + [node]), !builders.contains(builder),
                !volumes.contains(volume), tags[tag] == nil, remaining.isDisjoint(with: owned)
            else {
                throw AppTerminalError(
                    "LLB cleanup or baseline verification failed: "
                        + failures.joined(separator: "\n")
                )
            }
        }
        try p.remove()
        project = nil
    }
}
