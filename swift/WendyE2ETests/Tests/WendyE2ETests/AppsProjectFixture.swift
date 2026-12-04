import Foundation
import WendyE2ETesting

/// Edits only the public, test-owned project files in the local session.
enum AppsProjectFixture {
    /// Keep mkdir's fresh-directory refusal and init --here's actual inferred identity.
    static func initializePublishProject(_ cli: WendyE2ESession, directory: String) async throws {
        #if os(macOS) || os(Linux)
            try AppsFixtureFiles.withRoot(cli) {
                try $0.makeDirectory(directory, allowExisting: false)
            }
            let path = try workspacePath(cli, directory: directory)
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "/usr/bin/env",
                [
                    "-C", path, "wendy", "init", "--here",
                    "--target", "wendyos", "--language", "python", "--git-init", "no",
                    "--assistant", "skip",
                    "--no-extra-entitlements",
                ],
                seconds: 180
            )
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    static func initializePublishBranch(_ cli: WendyE2ESession, directory: String) async throws {
        #if os(macOS) || os(Linux)
            let path = try workspacePath(cli, directory: directory)
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "git",
                ["-C", path, "init", "-b", "e2e-first-publish"],
                seconds: 180
            )
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    private static func workspacePath(_ cli: WendyE2ESession, directory: String) throws -> String {
        _ = try AppsFixtureFiles.withRoot(cli) { files in
            try files.subdirectory(directory) { _ in true }
        }
        guard let cwd = cli.workingDirectory else {
            throw AppsFixtureFiles.Failure.unsupportedSession
        }
        return URL(fileURLWithPath: cwd).appendingPathComponent(directory).standardizedFileURL.path
    }

    static func writeHTTPProject(
        _ cli: WendyE2ESession,
        app: String,
        version: String = "1.0.0",
        port: Int
    ) throws {
        let config: [String: Any] = [
            "appId": app, "version": version, "language": "python",
            "env": [
                "E2E_APP_ID": app, "E2E_ATTEMPT": "", "E2E_HTTP_PORT": String(port),
                "DISPLAY_UNIT": version == "1.0.0" ? "fahrenheit" : "kelvin",
                "FILE_ONLY": "default",
                "E2E_FAIL_ON_BOOT_ID": "",
            ],
            "requiredEnv": ["E2E_ATTEMPT"],
            "entitlements": [
                ["type": "network", "mode": "host"], ["type": "http", "port": port],
            ],
        ]
        try AppsFixtureFiles.withRoot(cli) { files in
            try files.overwrite(encode(config), to: "wendy.json")
        }
    }

    static func projectData(_ cli: WendyE2ESession, directory: String = ".") throws -> Data {
        try AppsFixtureFiles.withRoot(cli) { try $0.read(directory + "/wendy.json") }
    }

    static func copyHTTPSettings(_ cli: WendyE2ESession, to directory: String) throws {
        try AppsFixtureFiles.withRoot(cli) { files in
            let source = try object(files.read("wendy.json"))
            let path = directory + "/wendy.json"
            var target = try object(files.read(path))
            for key in ["env", "requiredEnv", "entitlements"] {
                guard let value = source[key] else { throw AppsFixtureFiles.Failure.invalidJSON }
                target[key] = value
            }
            try files.write(encode(target), to: path)
        }
    }

    static func configurePromotion(_ cli: WendyE2ESession, attempt: String) throws {
        try AppsFixtureFiles.withRoot(cli) { files in
            var project = try object(files.read("wendy.json"))
            guard var environment = project["env"] as? [String: Any] else {
                throw AppsFixtureFiles.Failure.invalidJSON
            }
            project["language"] = "go"
            environment["E2E_ATTEMPT"] = attempt
            project["env"] = environment
            try files.write(encode(project), to: "wendy.json")
        }
    }

    static func bakeCachedVersionA(_ cli: WendyE2ESession) throws {
        try replaceVersion(cli, expected: "var imageVersion string", version: "1.0.0")
    }

    static func editSourceToVersionB(_ cli: WendyE2ESession) throws {
        try replaceVersion(cli, expected: "var imageVersion = \"1.0.0\"", version: "2.0.0")
    }

    /// Keep the existing shasum-compatible receipt alongside the actual binary.
    static func recordCompiledServer(
        _ cli: WendyE2ESession,
        path: String = "server",
        receipt: String
    ) throws -> AppsOCIFixture.Layer {
        try AppsFixtureFiles.withRoot(cli) { files in
            try files.validateDestination(receipt)
            let value = try AppsOCIFixture.digest(files, path: path)
            try files.write(Data("\(value.digest.dropFirst(7))  \(path)\n".utf8), to: receipt)
            return value
        }
    }

    /// Cleanup consumes only this owned regular-file presence marker.
    static func markDirectRun(_ cli: WendyE2ESession) throws {
        try AppsFixtureFiles.withRoot(cli) { try $0.ensureRegularFile("direct-owned-app") }
    }

    private static func replaceVersion(
        _ cli: WendyE2ESession,
        expected: String,
        version: String
    ) throws {
        try AppsFixtureFiles.withRoot(cli) { files in
            let data = try files.read("main.go")
            guard let source = String(data: data, encoding: .utf8), source.contains(expected) else {
                throw AppsFixtureFiles.Failure.invalidSource
            }
            // Refuse an unsafe second destination before changing either file.
            try files.validateDestination("version.txt")
            let changed = source.replacingOccurrences(
                of: expected,
                with: "var imageVersion = \"\(version)\""
            )
            try files.write(Data(changed.utf8), to: "main.go")
            try files.write(Data((version + "\n").utf8), to: "version.txt")
        }
    }

    private static func object(_ data: Data) throws -> [String: Any] {
        guard let value = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            throw AppsFixtureFiles.Failure.invalidJSON
        }
        return value
    }

    private static func encode(_ object: [String: Any]) throws -> Data {
        guard let data = try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])
        else { throw AppsFixtureFiles.Failure.invalidJSON }
        return data
    }
}
