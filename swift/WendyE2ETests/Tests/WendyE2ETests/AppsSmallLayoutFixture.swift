import Foundation
import WendyE2ETesting

#if os(macOS)
    import Darwin
#endif

#if os(macOS) || os(Linux)
    /// Builds the in-tree scratch workload using ordinary Go, Buildx and Docker
    /// commands. Only owned tags, containers, builder and output files are changed.
    enum AppsSmallLayoutFixture {
        enum Failure: Error, Equatable {
            case invalidInput, outputExists, unsupportedTools, invalidELF, invalidImage,
                invalidResponse, listenerUnavailable, invalidFailure, commandTimedOut
        }

        struct CommandFailure: Error, CustomStringConvertible {
            let command: String
            let code: Int
            let stdout: String
            let stderr: String
            var description: String { "\(command) exited \(code)\n\(stdout)\n\(stderr)" }
        }

        struct CleanupFailure: Error {
            let primary: (any Error)?
            let cleanup: any Error
        }

        struct Response: Codable, Equatable, Sendable {
            let app: String
            let attempt: String
            let version: String
            let unit: String
            let fileOnly: String
        }

        struct Layer: Codable, Sendable {
            let mediaType: String
            let digest: String
            let size: Int64
        }

        struct Image: Codable, Sendable {
            let layout: String
            let version: String
            let tag: String
            let binarySHA256: String
            let binaryBytes: Int64
            let manifest: String
            let layers: [Layer]
        }

        struct IntentionalFailure: Codable, Sendable {
            let layout: String
            let exit: String
            let reason: String
        }

        struct Report: Codable, Sendable {
            let attempt: String
            let go: String
            let port: Int
            let images: [Image]
            let actualHTTPResponses: [Response]
            let intentionalFailures: [IntentionalFailure]
        }

        static var sourceDirectory: String {
            URL(fileURLWithPath: AppsDeploymentFixture.observerPath)
                .deletingLastPathComponent().deletingLastPathComponent()
                .appendingPathComponent(".github/ci-tests/apps-deployments-small").path
        }

        /// The new output and versioned image tags are intentionally retained, as in
        /// the original preparer. A verification report exists only after all checks.
        static func prepare(
            _ cli: WendyE2ESession,
            output: String,
            port: Int,
            source: String = sourceDirectory
        ) async throws -> Report {
            #if os(macOS)
                guard cli.machine.isLocal, output.hasPrefix("/"), !output.utf8.contains(0),
                    (1024...65535).contains(port)
                else { throw Failure.invalidInput }
                let root = URL(fileURLWithPath: output).standardizedFileURL
                var info = stat()
                guard lstat(root.path, &info) != 0, errno == ENOENT else {
                    throw Failure.outputExists
                }
                // Validate actual regular source files and existing parent before any build.
                _ = try AppsFixtureFiles.withDirectory(
                    cli,
                    path: root.deletingLastPathComponent().path
                ) {
                    _ in true
                }
                let inputs = try AppsFixtureFiles.withDirectory(cli, path: source) { files in
                    (try files.read("main.go"), try files.read("Dockerfile"))
                }
                guard !inputs.0.isEmpty, !inputs.1.isEmpty else { throw Failure.invalidInput }
                let environment = try environment(cli)
                guard try await tool(cli, "/usr/bin/tar", ["--version"]).contains("bsdtar") else {
                    throw Failure.unsupportedTools
                }
                let compiler = try await tool(cli, "go", ["version"], environment: environment)
                _ = try await tool(cli, "docker", ["buildx", "version"], environment: environment)
                _ = try await tool(
                    cli,
                    "docker",
                    ["info", "--format", "{{.ServerVersion}}"],
                    environment: environment
                )
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
                try FileManager.default.createDirectory(
                    at: root,
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
                let attempt = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
                let builder = "e2e-apps-small-" + attempt
                var primary: (any Error)?
                var report: Report?
                do {
                    _ = try await tool(
                        cli,
                        "docker",
                        [
                            "buildx", "create", "--name", builder,
                            "--driver", "docker-container",
                        ],
                        environment: environment
                    )
                    var images: [Image] = []
                    for (label, version) in [("A", "1.0.0"), ("B", "2.0.0"), ("fail", "3.0.0")] {
                        let context = root.appendingPathComponent("context-" + label)
                        try FileManager.default.createDirectory(
                            at: context,
                            withIntermediateDirectories: false
                        )
                        try AppsFixtureFiles.withDirectory(cli, path: context.path) { files in
                            try files.write(inputs.0, to: "main.go")
                            try files.write(inputs.1, to: "Dockerfile")
                            try files.write(Data((version + "\n").utf8), to: "version.txt")
                        }
                        _ = try await tool(
                            cli,
                            "go",
                            [
                                "build", "-trimpath", "-buildvcs=false", "-ldflags",
                                "-s -w -X main.imageVersion=\(version)", "-o",
                                context.path + "/server",
                                context.path + "/main.go",
                            ],
                            environment: environment
                        )
                        let binary = try AppsFixtureFiles.withDirectory(cli, path: context.path) {
                            files in
                            var header = Data()
                            _ = try files.chunks("server", limit: 64 * 1_048_576) { chunk in
                                if header.count < 20 {
                                    header.append(chunk.prefix(20 - header.count))
                                }
                            }
                            guard header.count == 20,
                                Array(header.prefix(4)) == [0x7f, 0x45, 0x4c, 0x46],
                                header[4] == 2, header[5] == 1, header[18] == 183, header[19] == 0
                            else { throw Failure.invalidELF }
                            return try AppsOCIFixture.digest(files, path: "server")
                        }
                        let tag = "localhost/wendy-e2e-small:\(attempt)-\(label.lowercased())"
                        let archive = root.path + "/\(label).tar"
                        _ = try await tool(
                            cli,
                            "docker",
                            [
                                "buildx", "build", "--builder", builder,
                                "--platform", "linux/arm64", "--network", "none",
                                "--provenance=false",
                                "--sbom=false", "--build-arg", "APP_VERSION=\(version)",
                                "--build-arg",
                                "SOURCE_DATE_EPOCH=0", "--tag", tag, "--output",
                                "type=oci,dest=\(archive)",
                                "--output", "type=docker", "--file", context.path + "/Dockerfile",
                                context.path,
                            ],
                            environment: environment,
                            seconds: 180
                        )
                        let layout = root.appendingPathComponent(label)
                        try FileManager.default.createDirectory(
                            at: layout,
                            withIntermediateDirectories: false
                        )
                        // Our Buildx archive is data only: inspect entry types/paths before extraction.
                        let listing = try await tool(cli, "/usr/bin/tar", ["-tvf", archive])
                        guard !listing.isEmpty,
                            listing.split(whereSeparator: \.isNewline).allSatisfy({
                                $0.first == "-" || $0.first == "d"
                            })
                        else { throw Failure.invalidImage }
                        let names = try await tool(cli, "/usr/bin/tar", ["-tf", archive])
                        let entries = names.split(whereSeparator: \.isNewline).map(String.init)
                        guard entries.contains("index.json"), entries.contains("oci-layout"),
                            entries.allSatisfy(Self.isLayoutEntry)
                        else { throw Failure.invalidImage }
                        _ = try await tool(
                            cli,
                            "/usr/bin/tar",
                            [
                                "-xpf", archive, "-C", layout.path,
                                "--no-same-owner", "--no-same-permissions",
                            ]
                        )
                        let image = try AppsFixtureFiles.withDirectory(cli, path: layout.path) {
                            files in
                            let image = try AppsOCIFixture.arm64Image(files)
                            let index = try JSONDecoder().decode(
                                Index.self,
                                from: files.read("index.json")
                            )
                            guard index.manifests.count == 1,
                                index.manifests[0].digest == image.digest
                            else {
                                throw Failure.invalidImage
                            }
                            return image
                        }
                        let metadata = try AppsFixtureFiles.withDirectory(cli, path: layout.path) {
                            files in
                            let manifest = try JSONDecoder().decode(
                                Manifest.self,
                                from: files.read(blob(image.digest))
                            )
                            let config = try JSONDecoder().decode(
                                Configuration.self,
                                from: files.read(blob(image.configDigest))
                            )
                            return (manifest, config)
                        }
                        let inspected = try await tool(
                            cli,
                            "docker",
                            ["image", "inspect", tag],
                            environment: environment
                        )
                        let observed = try JSONDecoder().decode(
                            [InspectedImage].self,
                            from: Data(inspected.utf8)
                        )
                        guard observed.count == 1, observed[0].Os == "linux",
                            observed[0].Architecture == "arm64",
                            observed[0].RootFS.Layers == metadata.1.rootfs.diff_ids
                        else { throw Failure.invalidImage }
                        let actualVersion = try await tool(
                            cli,
                            "docker",
                            [
                                "run", "--rm", "--name",
                                "e2e-small-\(attempt)-version-\(label.lowercased())", "--label",
                                "sh.wendy.e2e.small=\(attempt)", tag, "--version",
                            ],
                            environment: environment
                        )
                        guard actualVersion == version else { throw Failure.invalidImage }
                        images.append(
                            Image(
                                layout: label,
                                version: version,
                                tag: tag,
                                binarySHA256: String(binary.digest.dropFirst(7)),
                                binaryBytes: binary.size,
                                manifest: image.digest,
                                layers: metadata.0.layers
                            )
                        )
                    }
                    report = try await verify(
                        cli,
                        images: images,
                        attempt: attempt,
                        port: port,
                        compiler: compiler,
                        environment: environment
                    )
                } catch { primary = error }
                // Cancellation must not cancel the scoped Docker cleanup commands.
                do {
                    try await Task.detached {
                        try await cleanup(
                            cli,
                            attempt: attempt,
                            builder: builder,
                            environment: environment
                        )
                    }.value
                } catch { throw CleanupFailure(primary: primary, cleanup: error) }
                if let primary { throw primary }
                guard let report else { throw Failure.invalidInput }
                try AppsFixtureFiles.withDirectory(cli, path: root.path) { files in
                    let encoder = JSONEncoder()
                    encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
                    try files.write(
                        encoder.encode(report) + Data("\n".utf8),
                        to: "local-verification.json"
                    )
                }
                return report
            #else
                throw Failure.unsupportedTools
            #endif
        }

        private struct Index: Decodable {
            struct Descriptor: Decodable { let digest: String }
            let manifests: [Descriptor]
        }
        private struct Manifest: Decodable { let layers: [Layer] }
        private struct Configuration: Decodable {
            struct RootFS: Decodable { let diff_ids: [String] }
            let rootfs: RootFS
        }
        private struct InspectedImage: Decodable {
            struct RootFSValue: Decodable { let Layers: [String] }
            let Os: String
            let Architecture: String
            let RootFS: RootFSValue
        }

        private static func blob(_ digest: String) -> String {
            "blobs/sha256/" + digest.dropFirst(7)
        }

        private static func isLayoutEntry(_ name: String) -> Bool {
            if ["index.json", "oci-layout", "blobs/", "blobs/sha256/"].contains(name) {
                return true
            }
            let prefix = "blobs/sha256/"
            guard name.hasPrefix(prefix) else { return false }
            let digest = name.dropFirst(prefix.count)
            return digest.count == 64
                && digest.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
        }

        /// Only public socket/plugin references enter an otherwise empty Docker config.
        static func environment(_ cli: WendyE2ESession) throws -> [String: String] {
            let inputs = ProcessInfo.processInfo.environment
            guard let host = inputs["WENDY_E2E_APPS_DOCKER_HOST"], host.hasPrefix("unix:///"),
                !host.contains("\n"), let plugins = inputs["WENDY_E2E_APPS_DOCKER_PLUGIN_DIR"],
                plugins.hasPrefix("/"),
                FileManager.default.isExecutableFile(atPath: plugins + "/docker-buildx"),
                let home = cli.env["HOME"]
            else { throw Failure.invalidInput }
            let config = URL(fileURLWithPath: home).appendingPathComponent(".apps-small-docker")
            try FileManager.default.createDirectory(
                at: config,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
            try AppsFixtureFiles.withDirectory(cli, path: config.path) { files in
                try files.write(
                    JSONSerialization.data(withJSONObject: ["cliPluginsExtraDirs": [plugins]]),
                    to: "config.json"
                )
            }
            return [
                "DOCKER_HOST": host, "DOCKER_CONFIG": config.path,
                "CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "arm64", "GOTOOLCHAIN": "local",
                "GOPROXY": "off", "GOSUMDB": "off",
            ]
        }

        private static func verify(
            _ cli: WendyE2ESession,
            images: [Image],
            attempt: String,
            port: Int,
            compiler: String,
            environment: [String: String]
        ) async throws -> Report {
            let app = "sh.wendy.e2e.small-local-" + attempt
            let variables = [
                "E2E_APP_ID": app, "E2E_ATTEMPT": attempt, "DISPLAY_UNIT": "celsius",
                "FILE_ONLY": "local-file", "E2E_HTTP_PORT": String(port),
                "APP_VERSION": "cannot-override-baked-version",
            ]
            var responses: [Response] = []
            for image in images.prefix(2) {
                let actual = try await withContainer(
                    cli,
                    tag: image.tag,
                    attempt: attempt,
                    variables: variables,
                    port: port,
                    environment: environment
                ) { _ in
                    try await response(
                        cli,
                        port: port,
                        expected: Response(
                            app: app,
                            attempt: attempt,
                            version: image.version,
                            unit: "celsius",
                            fileOnly: "local-file"
                        )
                    )
                }
                responses.append(actual)
            }
            let boot = try await tool(
                cli,
                "docker",
                [
                    "run", "--rm", "--name", "e2e-small-\(attempt)-boot",
                    "--label", "sh.wendy.e2e.small=\(attempt)", images[0].tag, "--boot-id",
                ],
                environment: environment
            )
            guard UUID(uuidString: boot) != nil else { throw Failure.invalidImage }
            var failures: [IntentionalFailure] = []
            for (index, extra) in [(2, [String: String]()), (0, ["E2E_FAIL_ON_BOOT_ID": boot])] {
                let image = images[index]
                let code = try await withContainer(
                    cli,
                    tag: image.tag,
                    attempt: attempt,
                    variables: variables.merging(extra) { _, value in value },
                    environment: environment
                ) { container in
                    let exit = try await tool(
                        cli,
                        "docker",
                        ["wait", container],
                        environment: environment,
                        seconds: 15
                    )
                    guard let status = Int(exit), status > 0 else { throw Failure.invalidFailure }
                    let logs = try await command(
                        cli,
                        "docker",
                        ["logs", container],
                        environment: environment
                    )
                    guard (logs.stdout + logs.stderr).contains("Intentional E2E startup failure")
                    else {
                        throw Failure.invalidFailure
                    }
                    return exit
                }
                failures.append(
                    IntentionalFailure(
                        layout: image.layout,
                        exit: code,
                        reason: index == 2 ? "version" : "declared boot id"
                    )
                )
            }
            let otherHost = try await withContainer(
                cli,
                tag: images[0].tag,
                attempt: attempt,
                variables: variables.merging(["E2E_FAIL_ON_BOOT_ID": UUID().uuidString]) {
                    _,
                    value in
                    value
                },
                port: port,
                environment: environment
            ) { _ in
                try await response(
                    cli,
                    port: port,
                    expected: Response(
                        app: app,
                        attempt: attempt,
                        version: "1.0.0",
                        unit: "celsius",
                        fileOnly: "local-file"
                    )
                )
            }
            responses.append(otherHost)
            return Report(
                attempt: attempt,
                go: compiler,
                port: port,
                images: images,
                actualHTTPResponses: responses,
                intentionalFailures: failures
            )
        }

        static func withContainer<Value: Sendable>(
            _ cli: WendyE2ESession,
            tag: String,
            attempt: String,
            variables: [String: String],
            port: Int? = nil,
            environment: [String: String],
            _ body: @Sendable (String) async throws -> Value
        ) async throws -> Value {
            let name = "e2e-small-" + UUID().uuidString.lowercased()
            var args = [
                "run", "--detach", "--name", name, "--label", "sh.wendy.e2e.small=\(attempt)",
            ]
            if let port { args += ["--publish", "127.0.0.1:\(port):\(port)"] }
            for (key, value) in variables.sorted(by: { $0.key < $1.key }) {
                args += ["--env", "\(key)=\(value)"]
            }
            args.append(tag)
            var primary: (any Error)?
            var value: Value?
            do {
                let identifier = try await tool(cli, "docker", args, environment: environment)
                guard identifier.count == 64,
                    identifier.utf8.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) }
                    )
                else {
                    throw Failure.invalidImage
                }
                value = try await body(identifier)
            } catch { primary = error }
            do {
                try await Task.detached {
                    // Name was generated before launch, so a failed/timed-out launch is recoverable too.
                    let existing = try await tool(
                        cli,
                        "docker",
                        [
                            "ps", "--all", "--filter", "name=^/\(name)$",
                            "--filter", "label=sh.wendy.e2e.small=\(attempt)", "--format",
                            "{{.ID}}",
                        ],
                        environment: environment
                    )
                    if !existing.isEmpty {
                        _ = try await tool(
                            cli,
                            "docker",
                            ["rm", "--force", name],
                            environment: environment
                        )
                    }
                }.value
            } catch { throw CleanupFailure(primary: primary, cleanup: error) }
            if let primary { throw primary }
            guard let value else { throw Failure.invalidInput }
            return value
        }

        static func response(
            _ cli: WendyE2ESession,
            port: Int,
            expected: Response
        ) async throws -> Response {
            let deadline = ContinuousClock.now.advanced(by: .seconds(15))
            while ContinuousClock.now < deadline {
                let result = try await cli.run(
                    executable: "/usr/bin/curl",
                    arguments: [
                        "--silent", "--show-error",
                        "--fail", "--connect-timeout", "2", "--max-time", "2", "--noproxy", "*",
                        "http://127.0.0.1:\(port)/",
                    ],
                    timeoutSeconds: 3
                )
                guard !result.timedOut else { throw Failure.commandTimedOut }
                if result.status.exitCode == 0 {
                    guard
                        let actual = try? JSONDecoder().decode(
                            Response.self,
                            from: Data(result.stdout.utf8)
                        ),
                        actual == expected
                    else { throw Failure.invalidResponse }
                    return actual
                }
                try await Task.sleep(for: .milliseconds(200))
            }
            throw Failure.listenerUnavailable
        }

        private static func cleanup(
            _ cli: WendyE2ESession,
            attempt: String,
            builder: String,
            environment: [String: String]
        ) async throws {
            let identifiers = try await tool(
                cli,
                "docker",
                [
                    "ps", "--all", "--filter",
                    "label=sh.wendy.e2e.small=\(attempt)", "--format", "{{.ID}}",
                ],
                environment: environment
            )
            .split(whereSeparator: \.isWhitespace).map(String.init)
            if !identifiers.isEmpty {
                _ = try await tool(
                    cli,
                    "docker",
                    ["rm", "--force"] + identifiers,
                    environment: environment
                )
            }
            let builders = try await tool(
                cli,
                "docker",
                ["buildx", "ls", "--format", "{{.Name}}"],
                environment: environment
            )
            if builders.split(whereSeparator: \.isNewline).contains(Substring(builder)) {
                _ = try await tool(
                    cli,
                    "docker",
                    ["buildx", "rm", builder],
                    environment: environment
                )
            }
            let remaining = try await tool(
                cli,
                "docker",
                [
                    "ps", "--all", "--filter",
                    "label=sh.wendy.e2e.small=\(attempt)", "--format", "{{.ID}}",
                ],
                environment: environment
            )
            guard remaining.isEmpty else { throw Failure.invalidImage }
        }

        private struct Streams: Sendable {
            let stdout: String
            let stderr: String
        }

        private static func command(
            _ cli: WendyE2ESession,
            _ executable: String,
            _ arguments: [String],
            environment: [String: String]? = nil,
            seconds: Int = 60
        ) async throws -> Streams {
            try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: [
                    "-u", "DOCKER_CONTEXT", "-u", "DOCKER_AUTH_CONFIG", "-u", "BUILDX_BUILDER",
                ]
                    + (environment ?? [:]).sorted(by: { $0.key < $1.key }).map {
                        "\($0.key)=\($0.value)"
                    } + [executable] + arguments,
                timeoutSeconds: Double(seconds),
                transcriptLimit: 2 * 1_048_576
            ) { process in
                try await process.closeStdin()
                let status = try await process.wait(
                    deadline: .now.advanced(by: .seconds(seconds + 5))
                )
                let stdout = String(decoding: try await process.stdoutSnapshot(), as: UTF8.self)
                let stderr = String(decoding: try await process.stderrSnapshot(), as: UTF8.self)
                guard !status.timedOut else { throw Failure.commandTimedOut }
                guard status.isSuccess else {
                    throw CommandFailure(
                        command: ([executable] + arguments).joined(separator: " "),
                        code: Int(status.code),
                        stdout: stdout,
                        stderr: stderr
                    )
                }
                return Streams(stdout: stdout, stderr: stderr)
            }
        }

        private static func tool(
            _ cli: WendyE2ESession,
            _ executable: String,
            _ arguments: [String],
            environment: [String: String]? = nil,
            seconds: Int = 60
        ) async throws -> String {
            try await command(
                cli,
                executable,
                arguments,
                environment: environment,
                seconds: seconds
            )
            .stdout.trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }

#endif
