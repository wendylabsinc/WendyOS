import Foundation
import Testing
import WendyE2ETesting

actor StagefileBuildFixture {
    static let dockerRoot = ProcessInfo.processInfo.environment["WENDY_E2E_STAGEFILE_DOCKER_ROOT"]
        .flatMap { $0.isEmpty ? nil : $0 }

    private let app = "e2e-stage-" + UUID().uuidString.lowercased()
    private let services = ["api", "worker", "extra"]
    private let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent()
    private var example: URL { repo.appendingPathComponent("Examples/IsolatedServices") }
    private var extraSource: String { "print('independent service for \(app)')\n" }
    private var initialTags: [String: String]?

    static func requirePrivateDocker(_ cli: WendyE2ESession, root: String) async throws {
        try #require(cli.machine.isLocal && cli.machine.os == .linux)
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try #require(root.hasPrefix("/"))
        let environment = ProcessInfo.processInfo.environment
        for key in [
            "WENDY_AGENT_SOCKET", "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_CONFIG", "BUILDX_CONFIG",
            "BUILDX_BUILDER", "WENDY_STAGEFILE_BACKEND",
        ] {
            try #require((environment[key] ?? "").isEmpty, "Unset \(key) for the private builder")
        }
        try await cli.sh(
            """
            set -eu
            self_ns=$(readlink /proc/self/ns/mnt) || exit 1
            init_ns=$(readlink /proc/1/ns/mnt) || exit 1
            for ns in "$self_ns" "$init_ns"; do
                LC_ALL=C expr "$ns" : 'mnt:\\[[1-9][0-9]*\\]$' >/dev/null || exit 1
            done
            test "$self_ns" != "$init_ns" || exit 1
            test "$(docker info --format '{{.DockerRootDir}}')" = \(LocalCLIAssertions.quote(root))
            """
        )
    }

    func prepare(_ cli: WendyE2ESession) async throws {
        let root = try #require(Self.dockerRoot)
        try await Self.requirePrivateDocker(cli, root: root)
        let before = try await tagInventory(cli)
        try await resources(cli, mode: "preflight")
        try await cli.sh("mkdir \(app)")
        initialTags = before

        let directory = try #require(cli.workingDirectory)
        let project = URL(fileURLWithPath: directory).appendingPathComponent(app)
        try Self.copyServices(from: example, to: project, extraSource: extraSource)
        try await cli.sh(
            "docker buildx create --name \(app) --driver docker-container --driver-opt network=host"
        )
    }

    static func copyServices(from example: URL, to project: URL, extraSource: String) throws {
        let bytes = try Data(contentsOf: example.appendingPathComponent("wendy.json"))
        guard var manifest = try JSONSerialization.jsonObject(with: bytes) as? [String: Any],
            var services = manifest["services"] as? [String: [String: Any]],
            Set(services.keys) == ["api", "worker"],
            services["worker"]?["dependsOn"] as? [String] == ["api"]
        else {
            throw AppTerminalError("Expected the IsolatedServices worker and its API dependency")
        }
        manifest["appId"] = project.lastPathComponent
        services["extra"] = ["context": "./extra"]
        manifest["services"] = services
        for role in ["api", "worker", "extra"] {
            let input = example.appendingPathComponent(role == "extra" ? "api" : role)
            let context = project.appendingPathComponent(role)
            try FileManager.default.createDirectory(at: context, withIntermediateDirectories: false)
            for name in ["build.stagefile.yaml", "build.stagefile.lock.yaml", "main.py"] {
                let source = input.appendingPathComponent(name)
                let destination = context.appendingPathComponent(name)
                try FileManager.default.copyItem(at: source, to: destination)
                // The non-root app must receive the checked-out file permissions even under the guest’s private umask.
                let mode = try FileManager.default.attributesOfItem(atPath: source.path)[
                    .posixPermissions
                ]
                guard let mode else {
                    throw AppTerminalError("Missing permission bits for " + name)
                }
                try FileManager.default.setAttributes(
                    [.posixPermissions: mode],
                    ofItemAtPath: destination.path
                )
            }
        }
        let extra = project.appendingPathComponent("extra/main.py")
        let handle = try FileHandle(forWritingTo: extra)
        do {
            try handle.truncate(atOffset: 0)
            try handle.write(contentsOf: Data(extraSource.utf8))
            try handle.close()
        } catch {
            try? handle.close()
            throw error
        }
        try JSONSerialization.data(
            withJSONObject: manifest,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        .write(to: project.appendingPathComponent("wendy.json"), options: .withoutOverwriting)
    }

    func buildAndInspect(_ cli: WendyE2ESession) async throws {
        let build =
            "cd \(app) && env BUILDX_BUILDER=\(app) XDG_CACHE_HOME=\"$HOME/cache-\(app)\" WENDY_RUN_NO_CLOUD_FALLBACK=1 "
            + "wendy build --builder docker --device 127.0.0.1:50051"
        try await cli.sh("\(build) --service worker </dev/null")
        try await requireImages(cli, expected: ["api", "worker"])
        try await cli.sh("\(build) </dev/null")
        try await requireImages(cli, expected: services)
    }

    private func requireImages(_ cli: WendyE2ESession, expected: [String]) async throws {
        let inventory = try await tagInventory(cli)
        let tags = Set(inventory.keys)
        let owned = Set(services.map { "\(app)-\($0):latest" })
        try #require(tags.intersection(owned) == Set(expected.map { "\(app)-\($0):latest" }))

        for name in expected {
            let input = example.appendingPathComponent(name == "extra" ? "api" : name)
            let originalLock = try String(
                contentsOf: input.appendingPathComponent("build.stagefile.lock.yaml"),
                encoding: .utf8
            )
            let actualLock = try await LocalCLIAssertions.read(
                cli,
                path: "\(app)/\(name)/build.stagefile.lock.yaml"
            )
            try #require(actualLock == originalLock)
            let lockLine = try #require(
                originalLock.split(separator: "\n").map { $0.trimmingCharacters(in: .whitespaces) }
                    .first { $0.hasPrefix("python:3.11-slim: sha256:") }
            )
            let base = lockLine.replacingOccurrences(of: ": ", with: "@")
            let dockerfile = try await LocalCLIAssertions.read(
                cli,
                path: "\(app)/\(name)/Dockerfile.generated"
            )
            let bases = dockerfile.split(separator: "\n").filter { $0.hasPrefix("FROM ") }
            try #require(bases.count == 1)
            var fields = bases[0].split(separator: " ").dropFirst()
            if fields.first?.hasPrefix("--platform=") == true { fields = fields.dropFirst() }
            try #require(fields == [Substring(base), "AS", "app"])
            let ignore = try await LocalCLIAssertions.read(
                cli,
                path: "\(app)/\(name)/Dockerfile.generated.dockerignore"
            )
            let rules = ignore.split(separator: "\n").filter { !$0.hasPrefix("#") }
            try #require(rules.first == "*" && rules.contains("!main.py"))
            try #require(
                Set(rules.dropFirst()).isSubset(of: ["!main.py", "!main.py/", "!main.py/**"])
            )

            let tag = "\(app)-\(name):latest"
            let entrypoint = try await cli.sh(
                "docker image inspect --format '{{json .Config.Entrypoint}}' \(tag)"
            ) { result in
                try result.requireSuccess()
                return try JSONDecoder().decode([String].self, from: Data(result.stdout.utf8))
            }
            try #require(entrypoint == ["python3", "main.py"])
            let expectedSource =
                name == "extra"
                ? extraSource
                : try String(contentsOf: input.appendingPathComponent("main.py"), encoding: .utf8)
            try await cli.sh(
                "docker run --rm --pull=never --network none --read-only --name \(app)-check-\(name) --entrypoint /bin/cat \(tag) main.py"
            ) { result in
                try result.requireSuccess()
                try #require(result.stdout.utf8.elementsEqual(expectedSource.utf8))
            }
        }
    }

    func cleanUp(_ cli: WendyE2ESession) async throws {
        guard let before = initialTags else { return }
        var errors: [String] = []
        do { try await resources(cli, mode: "cleanup") } catch {
            errors.append(String(describing: error))
        }
        do {
            try await cli.sh("rm -rf -- \(app) && test ! -e \(app) && test ! -L \(app)")
        } catch { errors.append("Removing owned project \(app): \(error)") }
        do {
            let after = try await tagInventory(cli)
            let missing = before.keys.filter { after[$0] != before[$0] }
            if !missing.isEmpty {
                errors.append("Pre-existing image tags changed: \(missing.sorted())")
            }
        } catch { errors.append("Final image inventory: \(error)") }
        try #require(errors.isEmpty, "\(errors.joined(separator: "\n"))")
    }

    private func tagInventory(_ cli: WendyE2ESession) async throws -> [String: String] {
        try await cli.sh("docker image ls --no-trunc --format '{{.Repository}}:{{.Tag}} {{.ID}}'") {
            result in
            try result.requireSuccess()
            var images: [String: String] = [:]
            for row in result.stdout.split(separator: "\n") {
                let fields = row.split(separator: " ")
                try #require(fields.count == 2, "Malformed Docker image inventory row: \(row)")
                let tag = String(fields[0])
                if tag == "<none>:<none>" { continue }
                let id = String(fields[1])
                if let other = images[tag] { try #require(other == id) }
                images[tag] = id
            }
            return images
        }
    }

    private func resources(_ cli: WendyE2ESession, mode: String) async throws {
        let script = repo.appendingPathComponent("swift/Scripts/E2ESourceBuildResources.py")
        let arguments = [script.path, "stagefile", app, mode].map(LocalCLIAssertions.quote)
        try await cli.sh("python3 " + arguments.joined(separator: " ")) { result in
            try #require(result.status.isSuccess, "\(result.readableStderr)")
        }
    }
}
