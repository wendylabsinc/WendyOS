import Foundation
import Testing
import WendyE2ETesting

extension SourceBuildFixture {
    nonisolated func managedBuildScenario() throws -> CLIAndAgentScenario {
        let verifyAgent = try HTTPAppFixture.managedAgentVerification()
        return CLIAndAgentScenario(
            before: { cli, agent in
                try await cli.sh("test -z \"${CONTAINERD_ADDRESS:-}${CONTAINERD_NAMESPACE:-}${BUILDKIT_HOST:-}${WENDY_BUILDKIT_HOST:-}\"")
                try await verifyAgent(cli, agent)
                try await self.preparePrivateBuild(cli, agent: agent)
            },
            after: { cli, _ in try await self.cleanUp(cli) }
        )
    }

    func exerciseBuildRecovery(_ cli: WendyE2ESession) async throws {
        let peer = try await startPeer(cli)
        try await prepareReleaseProject(cli)
        let releasePath = id + "/release.txt"
        try await LocalCLIAssertions.write(cli, path: releasePath, text: "1.0.0")
        let (url, _) = try await runReady(cli, app: id, port: port)
        let original = try await servedRelease(cli, url: url, release: "1.0.0")
        let inventoryBefore = try await inventory(cli)
        let installed = inventoryBefore.filter { $0.name == id }
        try #require(installed.count == 1 && installed[0].runningState == "RUNNING")
        try #require(installed[0].httpPort == port && installed[0].version == "1.0.0")
        try await requirePeer(cli, processID: peer)

        let invalid = "invalid-" + id
        try await LocalCLIAssertions.write(cli, path: releasePath, text: invalid)
        let failure = try await cli.sh(readyCommand(id)) { $0 }
        let rawLog = await Self.recordBuildFailureLog(cli, stderr: failure.normalizedStderr)
        try Self.requireBuildFailure(
            exit: failure.status.exitCode,
            stdout: failure.stdout,
            stderr: failure.stderr,
            log: rawLog,
            app: id,
            invalid: invalid
        )
        let surviving = try await servedRelease(cli, url: url, release: "1.0.0")
        try #require(surviving == original)
        try #require(try await inventory(cli) == inventoryBefore)
        try await requirePeer(cli, processID: peer)

        try await LocalCLIAssertions.write(cli, path: releasePath, text: "2.0.0")
        let (repairedURL, _) = try await runReady(cli, app: id, port: port)
        let repaired = try await servedRelease(cli, url: repairedURL, release: "2.0.0")
        try #require(repaired.process != original.process && repaired.instance != original.instance)
        try #require(repaired.image != original.image)
        try #require(try await inventory(cli) == inventoryBefore)
        try await requirePeer(cli, processID: peer)
    }

    private func prepareReleaseProject(_ cli: WendyE2ESession) async throws {
        let source = HTTPAppFixture.supportDirectory.appendingPathComponent("main.py").path
        try await cli.sh("cp \(LocalCLIAssertions.quote(source)) \(id)/app.py")
        try await LocalCLIAssertions.write(
            cli,
            path: id + "/wendy.json",
            text: """
                {"appId":"\(id)","platform":"linux","version":"1.0.0",
                 "entitlements":[{"type":"network","mode":"host"},{"type":"http","port":\(port)}],
                 "readiness":{"tcpSocket":{"port":\(port)},"timeoutSeconds":30}}
                """
        )
        try await LocalCLIAssertions.write(
            cli,
            path: id + "/validate_release.py",
            text: """
                import re, sys
                from pathlib import Path
                value = Path("release.txt").read_text()
                if not re.fullmatch(r"[0-9]+[.][0-9]+[.][0-9]+", value):
                    sys.exit("invalid release: " + value)
                """
        )
        try await LocalCLIAssertions.write(
            cli,
            path: id + "/Dockerfile",
            text: """
                FROM \(HTTPAppFixture.prebuiltImage) AS app
                WORKDIR /app
                COPY app.py validate_release.py release.txt ./
                RUN python /app/validate_release.py
                ENV E2E_HTTP_PORT=\(port)
                CMD ["sh","-ec","export E2E_HTTP_VERSION=$(cat /app/release.txt); exec python /app/app.py"]
                """
        )
    }

    private struct BuildOutcome: Decodable {
        let status, app, device, readiness, message: String
    }

    struct FailureEnvelope: Decodable {
        struct Detail: Decodable {
            let code, message: String
            let exit: Int
        }
        let error: Detail
    }

    private static func requireBuildFailure(
        exit: Int?,
        stdout: String,
        stderr: String,
        log: String?,
        app: String,
        invalid: String
    ) throws {
        try #require(exit == 6)
        let outcome = try JSONDecoder().decode(BuildOutcome.self, from: Data(stdout.utf8))
        try #require(outcome.status == "failed" && outcome.readiness == "not_checked")
        try #require(outcome.app == app && outcome.device == "127.0.0.1")
        let line = try #require(stderr.split(separator: "\n").last)
        let envelope = try JSONDecoder().decode(FailureEnvelope.self, from: Data(line.utf8))
        try #require(envelope.error.code == "build_failed" && envelope.error.exit == 6)
        try #require(envelope.error.message == outcome.message)
        let step = "RUN python /app/validate_release.py"
        let cause = "invalid release: " + invalid
        try #require(
            outcome.message.contains("build failed at [")
                && outcome.message.hasSuffix(step + ": " + cause)
        )
        let raw = try #require(log)
        try #require(raw.contains(step) && raw.contains(cause))
    }

    private struct ServedRelease: Equatable {
        let process, instance, image: String
    }

    private func servedRelease(
        _ cli: WendyE2ESession,
        url: String,
        release: String
    ) async throws
        -> ServedRelease
    {
        let pidAndStart = try await process(cli, app: id, port: port)
        let probe = try await FirstAppFixture.python(
            cli,
            """
            import hashlib, json, pathlib, re, subprocess, sys
            app, process, expected = sys.argv[1:]
            pid, start = process.split()
            assert pid.isdecimal() and start.isdecimal()
            proc = pathlib.Path("/proc") / pid
            assert (proc / "root/app/release.txt").read_bytes() == expected.encode()
            ctr = ["ctr", "-n", "default"]
            container = json.loads(subprocess.check_output(ctr + ["containers", "info", app]))
            ref = "docker.io/library/" + app + ":latest"
            assert container["ID"] == app and container["Image"] == ref
            rows = subprocess.check_output(ctr + ["images", "ls"], text=True).splitlines()
            digest, = [r.split()[2] for r in rows if r.split()[:1] == [ref]]
            assert re.fullmatch(r"sha256:[0-9a-f]{64}", digest)
            manifest = subprocess.check_output(ctr + ["content", "get", digest])
            assert "sha256:" + hashlib.sha256(manifest).hexdigest() == digest
            assert (proc / "stat").read_text().rsplit(")", 1)[1].split()[19] == start
            print(digest)
            """,
            arguments: [id, pidAndStart, release]
        )
        try probe.requireSuccess()
        let http = try await cli.sh(
            "curl --silent --show-error --fail --noproxy '*' --max-time 4 "
                + LocalCLIAssertions.quote(url + "/ready")
        ) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(
                HTTPAppFixture.Response.self,
                from: Data(result.stdout.utf8)
            )
        }
        try #require(
            http.app == id && http.version == release && UUID(uuidString: http.instance) != nil
        )
        try #require(http.requests > 0)
        try #require(try await process(cli, app: id, port: port) == pidAndStart)
        return ServedRelease(
            process: pidAndStart,
            instance: http.instance,
            image: probe.normalizedStdout
        )
    }
}
