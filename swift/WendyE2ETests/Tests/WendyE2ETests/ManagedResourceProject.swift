import Foundation
import WendyE2ETesting

#if os(Linux)
    import CDispatch
    import CoreFoundation
    import Glibc

    /// A claim on one local session directory, the private runtime and this Agent incarnation.
    struct ManagedResourceProject {
        private struct Identity: Codable, Equatable {
            let device: UInt64
            let inode: UInt64

            init(_ path: String, follow: Bool = true) throws {
                var info = stat()
                guard fstatat(AT_FDCWD, path, &info, follow ? 0 : AT_SYMLINK_NOFOLLOW) == 0 else {
                    throw AppTerminalError("Cannot identify \(path): errno \(errno)")
                }
                device = UInt64(info.st_dev)
                inode = UInt64(info.st_ino)
            }
        }

        private struct Receipt: Codable, Equatable {
            let app, fixture, selector, token, namespace: String
            let directory, docker, containerd: Identity
            let pid: Int32
            let birth: UInt64
        }

        let name, app, token, selector: String
        let work, source: URL
        private let resources: SourceBuildResources
        private let runDirectory: String

        init(
            _ cli: WendyE2ESession,
            name: String,
            app: String,
            owner: String,
            selector: String,
            root: String
        ) throws {
            guard cli.machine.isLocal, cli.machine.os == .linux,
                let cwd = cli.workingDirectory, cwd.hasPrefix("/"), cwd != "/",
                ["python-resources", "python-multiservice-resources"].contains(name),
                owner.utf8.count == 32,
                owner.utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }),
                selector == HTTPAppFixture.managedSelector,
                let run = WendyE2EEnvironment.runDirectory, run.hasPrefix("/")
            else { throw AppTerminalError("Invalid local managed resource target") }
            self.app = app
            self.name = name
            self.token = owner
            self.selector = selector
            runDirectory = run
            resources = try SourceBuildResources(
                resourceApp: app,
                multiservice: name == "python-multiservice-resources"
            )
            work = URL(fileURLWithPath: cwd).appendingPathComponent(app)
            source = URL(fileURLWithPath: root).appendingPathComponent(".github/ci-tests")
                .appendingPathComponent(name)
        }

        private func receipt() throws -> Receipt {
            let pidFile = URL(fileURLWithPath: runDirectory).appendingPathComponent(
                "managed-agent/pid"
            )
            guard
                let pid = Int32(
                    try String(contentsOf: pidFile, encoding: .utf8).trimmingCharacters(
                        in: .whitespacesAndNewlines
                    )
                ), pid > 0
            else {
                throw AppTerminalError("Invalid managed Agent PID")
            }
            let proc = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
            guard let end = proc.lastIndex(of: ")"),
                let birth = proc[proc.index(after: end)...].split(whereSeparator: \.isWhitespace)
                    .dropFirst(19).first.flatMap({ UInt64($0) })
            else { throw AppTerminalError("Missing managed Agent birth") }
            return try Receipt(
                app: app,
                fixture: name,
                selector: selector,
                token: token,
                namespace: FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/self/ns/mnt"
                ),
                directory: Identity(work.path, follow: false),
                docker: Identity("/run/docker.sock"),
                containerd: Identity("/run/containerd/containerd.sock"),
                pid: pid,
                birth: birth
            )
        }

        private func receiptBytes() throws -> Data {
            let encoder = JSONEncoder()
            encoder.outputFormatting = .sortedKeys
            return try encoder.encode(receipt())
        }

        func owned(_ cli: WendyE2ESession) throws -> Bool {
            let data = try AppsFixtureFiles.withRoot(cli) {
                try $0.readIfPresent(app + "/owner.json")
            }
            guard let data else { return false }
            let actual = try JSONDecoder().decode(Receipt.self, from: data)
            guard actual.token == token else { return false }
            guard data == (try receiptBytes()) else {
                throw AppTerminalError("Resource fixture ownership changed")
            }
            return true
        }

        func requireOwned(_ cli: WendyE2ESession) throws {
            guard try owned(cli) else {
                throw AppTerminalError("Missing resource ownership receipt")
            }
        }

        private func command(
            _ cli: WendyE2ESession,
            _ argv: [String],
            timeout: Int = 30
        ) async throws -> WendyE2EShellResult {
            let settings = [
                "DOCKER_HOST=unix:///run/docker.sock", "DOCKER_CONFIG=" + work.path + "/docker",
                "XDG_CACHE_HOME=" + work.path + "/cache", "WENDY_BUILDX_BUILDER=" + app,
                "NO_COLOR=1", "WENDY_RUN_NO_CLOUD_FALLBACK=1",
            ]
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: settings + argv,
                timeoutSeconds: timeout,
                requireUTF8: true
            )
            try result.requireSuccess()
            return result
        }

        private func checkResources(_ cli: WendyE2ESession, cleanup: Bool) async throws {
            try requireOwned(cli)
            let failures = await resources.reconcileGroups(cleanup: cleanup) { argv in
                try await command(cli, argv).stdout
            }
            guard failures.isEmpty else { throw AppTerminalError(failures.joined(separator: "\n")) }
        }

        func claim(_ cli: WendyE2ESession) throws {
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.makeDirectory(app, allowExisting: false)
                let acquired = try Identity(work.path, follow: false)
                do {
                    try files.write(receiptBytes(), to: app + "/owner.json")
                } catch {
                    // Only remove an empty directory created by this acquisition.
                    if try Identity(work.path, follow: false) != acquired || rmdir(work.path) != 0 {
                        throw AppTerminalError(
                            "Could not release incomplete resource claim: \(error), errno \(errno)"
                        )
                    }
                    throw error
                }
            }
        }

        func prepare(_ cli: WendyE2ESession) async throws {
            let keys = [
                "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "BUILDX_CONFIG", "BUILDKIT_HOST",
                "BUILDX_BUILDER", "WENDY_AGENT_SOCKET",
            ]
            try await cli.sh(keys.map { "test -z \"$" + $0 + "\"" }.joined(separator: " && "))
            let pid = try HTTPDockerSocket.requireLocalPeer(cli)
            let dockerd = try await cli.sh("command -v dockerd") { result in
                try result.requireSuccess()
                return result.stdout.trimmingCharacters(in: .newlines)
            }
            guard dockerd.hasPrefix("/"), try Identity("/proc/\(pid)/exe") == Identity(dockerd)
            else {
                throw AppTerminalError("Unexpected Docker socket owner")
            }
            let controllers = try String(
                contentsOfFile: "/sys/fs/cgroup/cgroup.controllers",
                encoding: .utf8
            )
            guard
                Set(controllers.split(whereSeparator: \.isWhitespace)).isSuperset(of: [
                    "cpu", "memory", "pids",
                ])
            else {
                throw AppTerminalError("Missing resource cgroup controllers")
            }
            let info = try await command(cli, ["docker", "info", "--format", "{{json .}}"])
            try ManagedResourceCapabilities.requireLimits(Data(info.stdout.utf8))
            try await checkResources(cli, cleanup: false)
            let project = work.appendingPathComponent("project")
            try FileManager.default.copyItem(at: source, to: project)
            try AppsFixtureFiles.withRoot(cli) { files in
                let path = app + "/project/wendy.json"
                let input = try files.read(path)
                guard FixtureJSONSyntax.problem(in: input) == nil,
                    var manifest = try JSONSerialization.jsonObject(with: input) as? [String: Any],
                    manifest["appId"] as? String == "sh.wendy.ci." + name
                else { throw AppTerminalError("Unexpected resource fixture manifest") }
                manifest["appId"] = app
                try files.overwrite(
                    JSONSerialization.data(withJSONObject: manifest, options: [.prettyPrinted])
                        + Data([10]),
                    to: path
                )
            }
        }

        func run(_ cli: WendyE2ESession) async throws -> WendyE2EShellResult {
            try requireOwned(cli)
            return try await command(
                cli,
                [
                    "wendy", "run", "--device", selector, "--prefix", work.path + "/project",
                    "--no-restart", "--skip-cloud-registration", "--builder", "docker",
                ],
                timeout: 240
            )
        }

        func remove(_ cli: WendyE2ESession) async throws {
            try requireOwned(cli)
            _ = try await command(
                cli,
                [
                    "wendy", "--json", "--device", selector, "device", "apps", "remove", app,
                    "--force", "--cleanup",
                ]
            )
        }

        func cleanUp(_ cli: WendyE2ESession) async throws {
            try await checkResources(cli, cleanup: true)
        }

        func release(_ cli: WendyE2ESession) throws {
            try requireOwned(cli)
            try FileManager.default.removeItem(at: work)
        }
    }
#endif

enum ManagedResourceCapabilities {
    static func requireLimits(_ json: Data) throws {
        struct Capabilities: Decodable {
            let MemoryLimit, CpuCfsPeriod, CpuCfsQuota, PidsLimit: Bool
        }
        guard FixtureJSONSyntax.problem(in: json) == nil else {
            throw AppTerminalError("Malformed Docker capabilities")
        }
        let info = try JSONDecoder().decode(Capabilities.self, from: json)
        guard info.MemoryLimit && info.CpuCfsPeriod && info.CpuCfsQuota && info.PidsLimit else {
            throw AppTerminalError("Docker requires memory, CPU period and quota, and PID limits")
        }
    }
}
