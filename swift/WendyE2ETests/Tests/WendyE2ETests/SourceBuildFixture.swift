import Foundation
import Testing
import WendyE2ETesting

struct SourceBuildFixture: Sendable {
    static let enabled = ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"

    private let id = "e2e-src-" + UUID().uuidString.lowercased()
    private let device = "127.0.0.1:50051"
    private let port = Int.random(in: 20000...29999)
    private let controlPort = Int.random(in: 30000...39999)
    private var control: String { id + "-peer" }
    private var command: String {
        "env WENDY_RUN_NO_CLOUD_FALLBACK=1 WENDY_BUILDX_BUILDER=\(id) DOCKER_HOST=unix:///var/run/docker.sock XDG_CACHE_HOME=\"$HOME/cache-\(id)\" wendy"
    }

    func exercise(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
        try #require(cli.machine.isLocal && cli.machine.os == .linux)
        try #require(agent.machine.isLocal && agent.machine.os == .linux)
        try #require(WendyE2EEnvironment.isolation == .perTest && !WendyE2EEnvironment.parallel)
        try #require(WendyE2EEnvironment.deviceAddress == device)
        let environment = ProcessInfo.processInfo.environment
        for key in [
            "WENDY_AGENT_SOCKET", "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_CONFIG", "BUILDX_CONFIG",
        ] {
            try #require((environment[key] ?? "").isEmpty, "Unset \(key) in the isolated guest")
        }
        let run = try #require(WendyE2EEnvironment.runDirectory)
        let pidFile = LocalCLIAssertions.quote(run + "/managed-agent/pid")
        try await cli.sh(
            """
            set -eu
            pid=$(cat \(pidFile))
            test "$(cat "/proc/$pid/comm")" = wendy-agent
            ss -Hltpn 'sport = :50051' | grep -F "pid=$pid,"
            docker info >/dev/null
            ctr -n default version
            """
        )
        let before = try await inventory(cli)
        try #require(!before.contains { $0.name == id || $0.name == control })
        try await resources(cli, cleanup: false)

        var primaryError: (any Error)?
        do {
            try await scaffold(cli, app: id, port: port)
            try await scaffold(cli, app: control, port: controlPort)
            try await edit(cli, app: control, message: control)
            let original = try await deploy(cli, app: id, port: port, message: "hello-world")
            let peer = try await deploy(cli, app: control, port: controlPort, message: control)

            try await edit(cli, app: id, message: "edited-\(id)")
            let edited = try await deploy(cli, app: id, port: port, message: "edited-\(id)")
            try #require(original != edited, "Redeploy must replace the running project")
            try #require(try await process(cli, app: control, port: controlPort) == peer)
            try await response(cli, url: "http://127.0.0.1:\(controlPort)", message: control)
            let unrelated = try await inventory(cli).filter { $0.name != id && $0.name != control }
            try #require(unrelated == before)
        } catch { primaryError = error }

        for app in [id, control] {
            do {
                if try await inventory(cli).contains(where: { $0.name == app }) {
                    try await cli.sh(
                        "\(command) --json --device \(device) device apps remove \(app) --force --cleanup"
                    )
                }
            } catch {
                Issue.record("Removing \(app) failed: \(error)")
                primaryError = primaryError ?? error
            }
        }
        do {
            try await resources(cli, cleanup: true)
            try #require(try await inventory(cli) == before)
        } catch {
            Issue.record("Source build cleanup failed for \(id): \(error)")
            primaryError = primaryError ?? error
        }
        if let primaryError { throw primaryError }
    }

    private func scaffold(_ cli: WendyE2ESession, app: String, port: Int) async throws {
        try await cli.sh(
            "\(command) init \(app) --target wendyos --language python --template simple-api "
                + "--var APP_ID=\(app) --var PORT=\(port) --assistant skip --git-init no </dev/null"
        )
        let path = app + "/wendy.json"
        let manifest = try await FirstAppFixture.manifest(cli, path: path)
        try #require(
            manifest["appId"] as? String == app && manifest["platform"] as? String == "linux"
        )
        let readiness = try #require(manifest["readiness"] as? [String: Any])
        let tcp = try #require(readiness["tcpSocket"] as? [String: Int])
        try #require(tcp["port"] == port)
        let dockerfile = try await LocalCLIAssertions.read(cli, path: app + "/Dockerfile")
        try #require(
            dockerfile.contains("COPY app.py .")
                && dockerfile.contains(#"CMD ["python", "app.py"]"#)
        )
        try await FirstAppFixture.validate(cli, path: path)
        try await cli.sh("cd \(app) && sha256sum Dockerfile app.py wendy.json")
    }

    private func edit(_ cli: WendyE2ESession, app: String, message: String) async throws {
        let path = app + "/app.py"
        let source = try await LocalCLIAssertions.read(cli, path: path)
        let original = #"return {"message": "hello-world"}"#
        try #require(source.components(separatedBy: original).count == 2)
        try await LocalCLIAssertions.write(
            cli,
            path: path,
            text: source.replacingOccurrences(
                of: original,
                with: "return {\"message\": \"\(message)\"}"
            )
        )
    }

    private func deploy(
        _ cli: WendyE2ESession,
        app: String,
        port: Int,
        message: String
    ) async throws -> String {
        let outcome = try await cli.sh(
            "\(command) run --prefix \(app) --device \(device) --builder docker --skip-cloud-registration "
                + "--detach --wait-ready --no-restart --json </dev/null"
        ) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(
                HTTPAppFixture.RunResult.self,
                from: Data(result.stdout.utf8)
            )
        }
        try #require(outcome.app == app && outcome.device == "127.0.0.1")
        try #require(outcome.status == "ready" && outcome.readiness == "passed")
        let url = try #require(outcome.url)
        let parts = try #require(URLComponents(string: url))
        let host = try #require(parts.host)
        try #require(parts.port == port && url == "http://\(host):\(port)")
        // The CLI can announce a guest interface IP for a loopback Agent connection.
        let addresses = try await cli.sh("ip -j address show") { result in
            try result.requireSuccess()
            return try JSONDecoder().decode([Interface].self, from: Data(result.stdout.utf8))
        }
        try #require(addresses.flatMap(\.addr_info).contains { $0.local == host })
        try await response(cli, url: url, message: message)
        let matches = try await inventory(cli).filter { $0.name == app }
        try #require(
            matches.count == 1 && matches[0].runningState == "RUNNING"
                && matches[0].version == "0.1.0"
        )
        return try await process(cli, app: app, port: port)
    }

    private struct Interface: Decodable {
        let addr_info: [Address]
        struct Address: Decodable { let local: String }
    }

    private func response(_ cli: WendyE2ESession, url: String, message: String) async throws {
        let result = try await cli.sh(
            "curl --silent --show-error --fail --noproxy '*' --max-time 4 \(LocalCLIAssertions.quote(url))"
        ) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode([String: String].self, from: Data(result.stdout.utf8))
        }
        try #require(result == ["message": message])
    }

    private func process(_ cli: WendyE2ESession, app: String, port: Int) async throws -> String {
        // Bind the served payload to this exact containerd task and to the rendered source bytes.
        try await cli.sh(
            """
            set -eu
            pid=$(ctr -n default tasks ls | awk '$1 == "\(app)" && $3 == "RUNNING" {print $2}')
            test -n "$pid"
            ss -Hltpn 'sport = :\(port)' | grep -F "pid=$pid," >&2
            cmp \(app)/app.py "/proc/$pid/root/app/app.py"
            awk '{print $1, $22}' "/proc/$pid/stat"
            """
        ) { result in
            try result.requireSuccess()
            return result.normalizedStdout
        }
    }

    private func inventory(_ cli: WendyE2ESession) async throws -> [HTTPAppFixture.App] {
        try await cli.sh("\(command) --json --device \(device) device apps list") { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(
                [HTTPAppFixture.App].self,
                from: Data(result.stdout.utf8)
            )
            .sorted { $0.name < $1.name }
        }
    }

    private func resources(_ cli: WendyE2ESession, cleanup: Bool) async throws {
        let result = try await FirstAppFixture.python(
            cli,
            """
            import os, pathlib, shutil, socket, subprocess, sys
            apps = sys.argv[1:3]
            builders = {apps[0] + suffix for suffix in ('', '-oci', '-mtls')}
            clean = sys.argv[3] == 'true'
            def lines(*args):
                return subprocess.check_output(args, text=True).splitlines()
            def owned_image(ref):
                return ref.rsplit('/', 1)[-1] in {app + ':latest' for app in apps}
            def inspect(remove):
                builders_found = builders.intersection(lines('docker', 'buildx', 'ls', '--format', '{{.Name}}'))
                agent_tags = [r for r in lines('ctr', '-n', 'default', 'images', 'ls', '-q') if owned_image(r)]
                local_tags = [r for r in lines('docker', 'image', 'ls', '--format', '{{.Repository}}:{{.Tag}}') if owned_image(r)]
                for prefix, found in [(('docker','buildx','rm'), builders_found),
                                      (('ctr','-n','default','images','rm'), agent_tags),
                                      (('docker','image','rm'), local_tags)]:
                    for name in found:
                        if not remove:
                            raise RuntimeError(f'unexpected owned resource: {name}')
                        subprocess.run([*prefix, name], check=True)
            cache = pathlib.Path(os.environ['HOME']) / ('cache-' + apps[0])
            if clean:
                if cache.exists():
                    shutil.rmtree(cache)
                inspect(True)
            assert not cache.exists()
            inspect(False)
            for name in lines('ctr', '-n', 'default', 'containers', 'ls', '-q'):
                assert name not in apps, name
            nodes = {'buildx_buildkit_' + b + '0' for b in builders}
            assert not nodes.intersection(lines('docker', 'ps', '-a', '--format', '{{.Names}}'))
            assert not {n + '_state' for n in nodes}.intersection(lines('docker', 'volume', 'ls', '-q'))
            for port in sys.argv[4:]:
                with socket.socket() as s:
                    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                    s.bind(('0.0.0.0', int(port)))
            """,
            arguments: [id, control, String(cleanup), String(port), String(controlPort)]
        )
        try result.requireSuccess()
    }
}
