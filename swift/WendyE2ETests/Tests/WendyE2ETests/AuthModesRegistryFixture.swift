#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    /// Ordinary tools against the explicitly provisioned disposable guest services.
    /// The Go payload is the harmless application under test, never a test driver or
    /// a source of CLI/Agent coverage. No runtime is provisioned by this fixture.
    struct AuthModesRegistryFixture: Sendable {
        struct Descriptor: Decodable, Sendable {
            let disposable: Bool
            let containerdAddress: String
            let ctrBinary: String
            let dockerBinDirectory: String
            let dockerConfigDirectory: String
            let dockerHost: String

            static func load(_ path: String, lifecycle: Bool) throws -> Self {
                let value = try JSONDecoder().decode(
                    Self.self,
                    from: Data(contentsOf: URL(fileURLWithPath: path))
                )
                try #require(
                    value.disposable
                        && ![
                            "/run/containerd/containerd.sock",
                            "/var/run/containerd/containerd.sock",
                        ].contains(value.containerdAddress)
                )
                try #require(value.dockerHost.hasPrefix("unix:///"))
                for path in [value.containerdAddress, String(value.dockerHost.dropFirst(7))] {
                    let attributes = try FileManager.default.attributesOfItem(atPath: path)
                    try #require(attributes[.type] as? FileAttributeType == .typeSocket)
                }
                for executable in [value.ctrBinary, value.dockerBinDirectory + "/docker"] {
                    try #require(FileManager.default.isExecutableFile(atPath: executable))
                }
                let config = URL(fileURLWithPath: value.dockerConfigDirectory)
                    .appendingPathComponent("config.json")
                if FileManager.default.fileExists(atPath: config.path) {
                    let fields = try #require(
                        JSONSerialization.jsonObject(with: Data(contentsOf: config))
                            as? [String: Any]
                    )
                    let credentialFree =
                        (fields["auths"] as? [String: Any] ?? [:]).isEmpty
                        && fields["credsStore"] == nil && fields["credHelpers"] == nil
                    try #require(credentialFree, "Use the dedicated credential-free builder config")
                }
                if lifecycle {
                    for path in ["/var/lib/wendy", "/run/containerd/fifo"] {
                        try #require(
                            FileManager.default.isWritableFile(atPath: path),
                            "Externally provisioned private runtime directories are required"
                        )
                    }
                }
                // Production Linux CLI registry delivery uses this loopback port.
                let socket = Glibc.socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
                try #require(socket >= 0)
                defer { _ = Glibc.close(socket) }
                var address = sockaddr_in()
                address.sin_family = sa_family_t(AF_INET)
                address.sin_port = UInt16(5000).bigEndian
                _ = inet_pton(AF_INET, "127.0.0.1", &address.sin_addr)
                let bound = withUnsafePointer(to: &address) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        Glibc.bind(socket, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                try #require(bound == 0, "Private registry port is already in use")
                return value
            }
        }

        let descriptor: Descriptor
        let cli: WendyE2ESession
        let root: URL
        let app =
            "e2e-auth-native-"
            + UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
        var keylessApp: String { app + "-keyless" }

        func tool(
            _ executable: String,
            _ arguments: [String],
            timeout: Int = 20,
            environment: [String: String]? = nil
        ) async throws -> String {
            let result = try await cli.run(
                executable: executable,
                arguments: arguments,
                environment: environment,
                timeoutSeconds: timeout,
                recording: .privateCommand
            )
            try AuthModesDirectCLI.requirePublic(Data(result.stdout.utf8), Data(result.stderr.utf8))
            guard !result.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
            try result.requireSuccess()
            return result.stdout
        }

        func backend(_ arguments: [String]) async throws -> String {
            try await tool(
                descriptor.ctrBinary,
                ["--address", descriptor.containerdAddress, "--namespace", "default"] + arguments
            )
        }

        func imageRefs() async throws -> [String: String] {
            var result: [String: String] = [:]
            for row in try await backend(["images", "list"]).split(separator: "\n").dropFirst() {
                let fields = row.split(whereSeparator: \.isWhitespace)
                try #require(fields.count >= 3 && result[String(fields[0])] == nil)
                result[String(fields[0])] = String(fields[2])
            }
            return result
        }

        func containerIDs() async throws -> Set<String> {
            Set(
                try await backend(["containers", "list", "--quiet"]).split(
                    whereSeparator: \.isNewline
                ).map(String.init)
            )
        }

        func ownsImage(_ ref: String) -> Bool {
            let name = String(ref.split(separator: "/").last ?? "").split(separator: ":").first
            return name == Substring(app) || name == Substring(keylessApp)
        }

        func buildProject(port: UInt16) async throws -> URL {
            let project = root.appendingPathComponent(app)
            try FileManager.default.createDirectory(at: project, withIntermediateDirectories: false)
            var environment = AuthModesDirectCLI.privateEnvironment(cli, configDirectory: root)
            environment.removeValue(forKey: "GOCOVERDIR")
            environment["CGO_ENABLED"] = "0"
            environment["GOCACHE"] = AuthModesFixture.root + "/Build/auth-modes-go-cache"
            _ = try await tool(
                "/usr/local/bin/go",
                [
                    "build", "-trimpath", "-ldflags", "-X main.fixturePort=\(port)", "-o",
                    project.appendingPathComponent("app").path,
                    AuthModesFixture.root + "/.github/ci-tests/http-app-loop/registry/main.go",
                ],
                timeout: 60,
                environment: environment
            )
            try Data(
                "FROM scratch\nCOPY app /app\nCOPY marker /marker\nENTRYPOINT [\"/app\"]\n".utf8
            ).write(to: project.appendingPathComponent("Dockerfile"))
            return project
        }

        func prepare(
            _ project: URL,
            app: String,
            version: String,
            marker: String,
            network: Bool = true
        ) throws {
            var config: [String: Any] = ["appId": app, "version": version, "platform": "linux"]
            if network { config["entitlements"] = [["type": "network", "mode": "host"]] }
            try JSONSerialization.data(withJSONObject: config).write(
                to: project.appendingPathComponent("wendy.json")
            )
            try Data(marker.utf8).write(to: project.appendingPathComponent("marker"))
        }

        struct Launch: Sendable {
            let executable: String
            let arguments: [String]
            let environment: [String: String]
        }
        func launch(
            _ computer: AuthModesComputer,
            project: URL,
            chunking: String,
            mode: [String]
        ) -> Launch {
            var environment = AuthModesDirectCLI.privateEnvironment(
                cli,
                configDirectory: computer.directory
            )
            environment["PATH"] =
                descriptor.dockerBinDirectory + ":" + (environment["PATH"] ?? "/usr/bin:/bin")
            environment["DOCKER_HOST"] = descriptor.dockerHost
            environment["DOCKER_CONFIG"] = descriptor.dockerConfigDirectory
            let binary =
                (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin")
                + "/wendy"
            return Launch(
                executable: binary,
                arguments: [
                    "--json=false", "--device", computer.address, "run", "--prefix", project.path,
                    "--builder", "docker", "--build-type", "docker", "--dockerfile", "Dockerfile",
                    "--no-restart", "--chunking", chunking, "--skip-cloud-registration",
                ] + mode,
                environment: environment
            )
        }
        func deploy(
            _ computer: AuthModesComputer,
            project: URL,
            chunking: String,
            mode: [String]
        ) async throws -> AuthModesDirectCLI.Output {
            let launch = launch(computer, project: project, chunking: chunking, mode: mode)
            let result = try await cli.run(
                executable: launch.executable,
                arguments: launch.arguments,
                environment: launch.environment,
                timeoutSeconds: 90,
                recording: .privateCommand
            )
            let stdout = Data(result.stdout.utf8)
            let stderr = Data(result.stderr.utf8)
            try AuthModesDirectCLI.requirePublic(stdout, stderr)
            guard !result.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
            return .init(result: result, stdoutBytes: stdout, stderrBytes: stderr)
        }

        struct App: Decodable {
            let name: String
            let version: String
            let runningState: String
        }
        func inventory(_ computer: AuthModesComputer, keyless: Bool = false) async throws -> [App] {
            let result = try await computer.success(
                ["device", "apps", "list"],
                connectionNotice: keyless
            )
            return try JSONDecoder().decode([App].self, from: result.stdoutBytes)
        }

        func imageDigest(
            app: String,
            project: URL,
            version: String,
            marker: String
        ) async throws -> String {
            let info = try await backend(["containers", "info", app])
            let container = try #require(
                JSONSerialization.jsonObject(with: Data(info.utf8)) as? [String: Any]
            )
            let image = try #require(container["Image"] as? String)
            let folder = root.appendingPathComponent("image-" + UUID().uuidString)
            try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: false)
            defer { AuthModesInstallerFixture.remove(folder) }
            let archive = folder.appendingPathComponent("image.tar")
            _ = try await backend(["images", "export", archive.path, image])
            func extract(_ member: String, from archive: URL) async throws {
                _ = try await tool(
                    "/usr/bin/tar",
                    ["-xf", archive.path, "-C", folder.path, "--", member]
                )
            }
            func object(_ file: URL) throws -> [String: Any] {
                try #require(
                    JSONSerialization.jsonObject(with: Data(contentsOf: file)) as? [String: Any]
                )
            }
            func blob(_ descriptor: [String: Any]) async throws -> URL {
                let digest = try #require(descriptor["digest"] as? String)
                let fields = digest.split(separator: ":")
                try #require(
                    fields.count == 2 && fields[0] == "sha256" && fields[1].count == 64
                        && fields[1].allSatisfy(\.isHexDigit)
                )
                let name = "blobs/sha256/" + fields[1]
                let file = folder.appendingPathComponent(name)
                try await extract(name, from: archive)
                let sha = try await tool("/usr/bin/sha256sum", [file.path])
                #expect(sha.split(whereSeparator: \.isWhitespace).first == fields[1])
                return file
            }
            try await extract("index.json", from: archive)
            let index = try object(folder.appendingPathComponent("index.json"))
            let entries = try #require(index["manifests"] as? [[String: Any]])
            try #require(entries.count == 1)
            var descriptor = entries[0]
            var manifest = try object(try await blob(descriptor))
            for _ in 0..<4 {
                guard let manifests = manifest["manifests"] as? [[String: Any]] else { break }
                let linux = manifests.filter {
                    ($0["platform"] as? [String: Any])?["os"] as? String == "linux"
                }
                try #require(linux.count == 1)
                descriptor = linux[0]
                manifest = try object(try await blob(descriptor))
            }
            let layers = try #require(manifest["layers"] as? [[String: Any]])
            var actualMarker: Data?
            var actualApp: Data?
            var executable = false
            for layer in layers {
                let file = try await blob(layer)
                let names = try await tool("/usr/bin/tar", ["-tf", file.path]).split(
                    whereSeparator: \.isNewline
                ).map(String.init)
                for name in names where ["app", "./app", "marker", "./marker"].contains(name) {
                    try await extract(name, from: file)
                    let output = folder.appendingPathComponent(name)
                    let attributes = try FileManager.default.attributesOfItem(atPath: output.path)
                    try #require(attributes[.type] as? FileAttributeType == .typeRegular)
                    if name.hasSuffix("marker") {
                        actualMarker = try Data(contentsOf: output)
                    } else {
                        actualApp = try Data(contentsOf: output)
                        executable =
                            ((attributes[.posixPermissions] as? NSNumber)?.intValue ?? 0) & 0o111
                            == 0o111
                    }
                }
            }
            let appBytesMatch =
                try actualApp == Data(contentsOf: project.appendingPathComponent("app"))
            #expect(appBytesMatch && executable && actualMarker == Data(marker.utf8))
            return try #require(descriptor["digest"] as? String)
        }

        func http(port: UInt16) async throws -> String {
            try await tool(
                "/usr/bin/curl",
                ["--silent", "--show-error", "--max-time", "1", "http://127.0.0.1:\(port)/"],
                timeout: 3
            )
        }

        func waitHTTP(port: UInt16, marker: String, input: String? = nil) async throws -> String {
            let deadline = ContinuousClock.now.advanced(by: .seconds(15))
            while ContinuousClock.now < deadline {
                // HTTP readiness retries are scoped to this owned application's start.
                let response = try await cli.run(
                    executable: "/usr/bin/curl",
                    arguments: [
                        "--silent", "--show-error", "--max-time", "1", "http://127.0.0.1:\(port)/",
                    ],
                    timeoutSeconds: 3,
                    recording: .privateCommand
                )
                try AuthModesDirectCLI.requirePublic(
                    Data(response.stdout.utf8),
                    Data(response.stderr.utf8)
                )
                guard !response.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
                if response.status.isSuccess {
                    let base =
                        "^" + NSRegularExpression.escapedPattern(for: marker)
                        + "instance:[0-9a-f]{32}\\n"
                    if let input {
                        let complete =
                            base + "input:" + NSRegularExpression.escapedPattern(for: input)
                            + "\\n$"
                        if response.stdout.range(of: complete, options: .regularExpression) != nil {
                            return response.stdout
                        }
                        try #require(
                            response.stdout.range(
                                of: base + "input:\\n$",
                                options: .regularExpression
                            ) != nil,
                            "Foreground HTTP response must belong to this image and expected input"
                        )
                    } else {
                        try #require(
                            response.stdout.range(of: base + "$", options: .regularExpression)
                                != nil,
                            "HTTP response must match this image and a fresh application instance"
                        )
                        return response.stdout
                    }
                }
                try #require(
                    response.status.isSuccess || response.status.exitCode == 7
                        || response.status.exitCode == 28,
                    "Only connection readiness failures may be retried"
                )
                try await Task.sleep(for: .milliseconds(50))
            }
            throw AuthModesReadiness.Failure.deadline
        }

        func cleanup(initialImages: [String: String], initialContainers: Set<String>) async throws {
            // Both IDs and refs were absent before entering this cleanup scope.
            for id in [app, keylessApp] {
                if try await containerIDs().contains(id) {
                    let tasks = try await backend(["tasks", "list", "--quiet"]).split(
                        whereSeparator: \.isNewline
                    )
                    if tasks.contains(Substring(id)) {
                        _ = try await backend(["tasks", "delete", "--force", id])
                    }
                    _ = try await backend(["containers", "delete", id])
                }
            }
            for ref in try await imageRefs().keys where ownsImage(ref) {
                _ = try await backend(["images", "remove", ref])
            }
            #expect(try await imageRefs() == initialImages)
            #expect(try await containerIDs() == initialContainers)
        }
    }
#endif
