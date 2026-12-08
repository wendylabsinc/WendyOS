import Foundation
import WendyE2ETesting

extension DockerTargetProject {
    static func checkedWork(_ cli: WendyE2ESession) async throws -> URL {
        guard StagefileLLBFixture.enabled, let expectedRoot = StagefileLLBFixture.dockerRoot,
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
        return URL(fileURLWithPath: work)
    }

    var sentinelServer: String {
        """
        from http.server import BaseHTTPRequestHandler, HTTPServer
        import json
        class H(BaseHTTPRequestHandler):
            def do_GET(self):
                body = json.dumps({"sentinel": "\(app)"}).encode()
                self.send_response(200)
                self.end_headers()
                self.wfile.write(body)
        HTTPServer(("127.0.0.1", 8080), H).serve_forever()
        """
    }

    func observeSentinel(
        _ cli: WendyE2ESession,
        id sentinelID: String?,
        label: String = DockerTargetContract.label
    ) async throws -> DockerTargetContract.Sentinel {
        let name = app + "-sentinel"
        let raw = Data(try await output(cli, ["container", "inspect", name]).utf8)
        let value: DockerTargetContract.Container = try Self.one(raw)
        try value.requireOwner(app: app, name: name, label: label)
        guard value.Id == sentinelID, value.State.Running,
            let json = try JSONSerialization.jsonObject(with: raw) as? [[String: Any]],
            let state = json.first?["State"] as? [String: Any]
        else { throw AppTerminalError("Sentinel was replaced or stopped") }
        guard try await http(cli, id: value.Id) == ["sentinel": app] else {
            throw AppTerminalError("Wrong sentinel HTTP payload")
        }
        return try DockerTargetContract.Sentinel(id: value.Id, image: value.Image, state: state)
    }

    func http(_ cli: WendyE2ESession, id: String) async throws -> [String: String] {
        let deadline = ContinuousClock.now.advanced(by: .seconds(15))
        while true {
            let response = try await docker(
                cli,
                [
                    "exec", id, "python3", "-c",
                    "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8080',timeout=2).read().decode())",
                ],
                timeout: 5
            )
            if response.status.isSuccess {
                return try JSONDecoder().decode(
                    [String: String].self,
                    from: Data(response.stdout.utf8)
                )
            }
            guard ContinuousClock.now < deadline else {
                throw AppTerminalError("Sentinel HTTP timeout: " + response.stderr)
            }
            try await Task.sleep(for: .milliseconds(150))
        }
    }

    func docker(
        _ cli: WendyE2ESession,
        _ args: [String],
        timeout: Int = 30
    ) async throws -> WendyE2EShellResult {
        try checkRoot()
        return try await cli.run(
            executable: "/usr/bin/env",
            arguments: environment + ["docker"] + args,
            timeoutSeconds: timeout,
            requireUTF8: true
        )
    }

    func output(_ cli: WendyE2ESession, _ args: [String]) async throws -> String {
        let result = try await docker(cli, args)
        try result.requireSuccess()
        return result.stdout
    }

    func lines(_ cli: WendyE2ESession, _ args: [String]) async throws -> Set<String> {
        Set(try await output(cli, args).split(separator: "\n").map(String.init))
    }

    private static func one<T: Decodable>(_ data: Data) throws -> T {
        let values = try JSONDecoder().decode([T].self, from: data)
        guard values.count == 1 else {
            throw AppTerminalError("Expected exactly one Docker inspect result")
        }
        return values[0]
    }

    func inspect<T: Decodable>(
        _ cli: WendyE2ESession,
        _ kind: String,
        _ ref: String
    ) async throws -> T {
        try Self.one(Data(try await output(cli, [kind, "inspect", ref]).utf8))
    }

    func tags(_ cli: WendyE2ESession) async throws -> [String: String] {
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

}
