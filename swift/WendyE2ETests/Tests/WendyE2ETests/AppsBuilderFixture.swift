import Foundation
import WendyE2ETesting

/// Local setup shared by the actual publish/promote scenarios. Native file
/// operations stay in the isolated HOME/workspace; tools use the session argv API.
enum AppsBuilderFixture {
    enum Failure: Error, Equatable { case invalidConfiguration }

    struct CleanupFailure: Error {
        let primary: (any Error)?
        let cleanup: any Error
    }

    /// Bake the in-tree HTTP server into a scratch Dockerfile context. This
    /// uses the local standard-library toolchain, with no base-image download.
    static func writeSmallContext(_ cli: WendyE2ESession, directory: String) async throws {
        try copySmallSource(cli, directory: directory)
        try AppsFixtureFiles.withRoot(cli) { files in
            try files.validateDestination(directory + "/version.txt")
            try files.write(Data("1.0.0\n".utf8), to: directory + "/version.txt")
        }
        try await compileSmallServer(cli, directory: directory, linkedVersion: "1.0.0")
    }

    static func copySmallSource(_ cli: WendyE2ESession, directory: String = ".") throws {
        #if os(macOS) || os(Linux)
            let source = try AppsFixtureFiles.withDirectory(
                cli,
                path: AppsSmallLayoutFixture.sourceDirectory
            ) { files in
                (try files.read("main.go"), try files.read("Dockerfile"))
            }
            try AppsFixtureFiles.withRoot(cli) { files in
                // Refuse either unsafe destination before changing either source file.
                try files.validateDestination(directory + "/main.go")
                try files.validateDestination(directory + "/Dockerfile")
                try files.write(source.0, to: directory + "/main.go")
                try files.write(source.1, to: directory + "/Dockerfile")
            }
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    /// Nil preserves the source's baked version, including promotion's later B edit.
    static func compileSmallServer(
        _ cli: WendyE2ESession,
        directory: String = ".",
        linkedVersion: String? = nil
    ) async throws {
        #if os(macOS) || os(Linux)
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.validateDestination(directory + "/server")
                _ = try files.read(directory + "/main.go")
            }
            guard let cwd = cli.workingDirectory else { throw Failure.invalidConfiguration }
            var flags = "-s -w"
            if let linkedVersion {
                guard ["1.0.0", "2.0.0", "3.0.0"].contains(linkedVersion) else {
                    throw Failure.invalidConfiguration
                }
                flags += " -X main.imageVersion=" + linkedVersion
            }
            let path = URL(fileURLWithPath: cwd).appendingPathComponent(directory)
                .standardizedFileURL.path
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "go",
                [
                    "-C", path, "build", "-trimpath",
                    "-buildvcs=false", "-ldflags", flags, "-o", "server", "main.go",
                ],
                environment: [
                    "CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "arm64",
                    "GOPROXY": "off", "GOSUMDB": "off", "GOTOOLCHAIN": "local",
                ],
                seconds: 180
            )
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    static func withBuilder(
        _ cli: WendyE2ESession,
        _ body: @Sendable () async throws -> Void
    ) async throws {
        #if os(macOS) || os(Linux)
            let settings = try configuration(cli)
            try configure(cli, settings: settings)
            _ = try await AppsSmallLayoutFixture.tool(cli, "docker", ["buildx", "version"])
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                ["info", "--format", "{{.ServerVersion}}"]
            )
            var primary: (any Error)?
            do {
                try await body()
            } catch { primary = error }
            do {
                try await Task.detached { try await removeBuilder(cli, name: settings.builder) }
                    .value
            } catch { throw CleanupFailure(primary: primary, cleanup: error) }
            if let primary { throw primary }
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    private struct Configuration: Sendable {
        let home: String
        let relativeConfig: String
        let plugins: String
        let builder: String
    }

    private static func configuration(_ cli: WendyE2ESession) throws -> Configuration {
        let plugins = try AppsDeploymentFixture.setting("WENDY_E2E_APPS_DOCKER_PLUGIN_DIR")
        guard cli.machine.isLocal, let home = cli.env["HOME"], home.hasPrefix("/"),
            let config = cli.env["DOCKER_CONFIG"], config.hasPrefix(home + "/"),
            !config.utf8.contains(0), let base = cli.env["WENDY_BUILDX_BUILDER"],
            base.hasPrefix("e2e-apps-"),
            UUID(uuidString: String(base.dropFirst("e2e-apps-".count))) != nil,
            plugins.hasPrefix("/"),
            FileManager.default.isExecutableFile(atPath: plugins + "/docker-buildx")
        else { throw Failure.invalidConfiguration }
        let relative = String(config.dropFirst(home.count + 1))
        guard !relative.contains("/"), relative != ".", relative != "..", !relative.isEmpty else {
            throw Failure.invalidConfiguration
        }
        return Configuration(
            home: home,
            relativeConfig: relative,
            plugins: plugins,
            builder: base + "-oci"
        )
    }

    private static func configure(_ cli: WendyE2ESession, settings: Configuration) throws {
        try AppsFixtureFiles.withDirectory(cli, path: settings.home) { files in
            let config = settings.relativeConfig
            try files.makeDirectory(config)
            try files.makeDirectory(config + "/cli-plugins")
            try files.write(
                JSONSerialization.data(withJSONObject: ["cliPluginsExtraDirs": [settings.plugins]]),
                to: config + "/config.json"
            )
            // Product's credential-free Docker config preserves this standard
            // plugin link, not cliPluginsExtraDirs from config.json.
            try files.requireSymbolicLink(
                config + "/cli-plugins/docker-buildx",
                to: settings.plugins + "/docker-buildx"
            )
        }
    }

    private static func removeBuilder(_ cli: WendyE2ESession, name: String) async throws {
        #if os(macOS) || os(Linux)
            // A successful list distinguishes absence from a failed inspect.
            // Never remove a different builder or prune the shared engine.
            let names = try await AppsSmallLayoutFixture.tool(
                cli,
                "docker",
                ["buildx", "ls", "--format", "{{.Name}}"]
            )
            if names.split(whereSeparator: \.isNewline).contains(Substring(name)) {
                _ = try await AppsSmallLayoutFixture.tool(cli, "docker", ["buildx", "rm", name])
            }
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }
}
