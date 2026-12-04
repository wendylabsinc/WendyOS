import Foundation
import Testing
import WendyE2ETesting

extension SourceBuildFixture {
    nonisolated func managedBuildScenario() throws -> CLIAndAgentScenario {
        let verifyAgent = try HTTPAppFixture.managedAgentVerification()
        return CLIAndAgentScenario(
            before: { cli, agent in
                try await cli.sh(
                    "test -z \"${CONTAINERD_ADDRESS:-}${CONTAINERD_NAMESPACE:-}${BUILDKIT_HOST:-}${WENDY_BUILDKIT_HOST:-}\""
                )
                try await verifyAgent(cli, agent)
                try await self.preparePrivateBuild(cli, agent: agent)
            },
            after: { cli, _ in try await self.cleanUp(cli) }
        )
    }

    func exerciseReleaseReadiness(_ cli: WendyE2ESession) async throws {
        _ = try await deployInitialRelease(cli)
    }

    private func deployInitialRelease(_ cli: WendyE2ESession) async throws
        -> (String, ServedRelease, [HTTPAppFixture.App])
    {
        try await prepareReleaseProject(cli)
        let releasePath = id + "/release.txt"
        try await LocalCLIAssertions.write(cli, path: releasePath, text: "1.0.0")
        let (url, _) = try await runReady(cli, app: id, port: port)
        let original = try await servedRelease(cli, url: url, release: "1.0.0")
        let inventoryBefore = try await inventory(cli)
        let installed = inventoryBefore.filter { $0.name == id }
        try #require(installed.count == 1 && installed[0].runningState == "RUNNING")
        try #require(installed[0].httpPort == port && installed[0].version == "1.0.0")
        return (url, original, inventoryBefore)
    }

    func exerciseBuildRecovery(_ cli: WendyE2ESession) async throws {
        let peer = try await startPeer(cli)
        let (url, original, inventoryBefore) = try await deployInitialRelease(cli)
        let releasePath = id + "/release.txt"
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

    static func deployedManifest(app: String, container: Data, images: String) throws -> String {
        struct Info: Decodable { let ID, Image: String }
        let info = try JSONDecoder().decode(Info.self, from: container)
        let reference = "docker.io/library/" + app + ":latest"
        guard info.ID == app, info.Image == reference else {
            throw AppTerminalError("Unexpected container or image for " + app)
        }
        let rows = images.split(separator: "\n").map { $0.split(whereSeparator: \.isWhitespace) }
            .filter { $0.first == Substring(reference) }
        guard rows.count == 1, rows[0].count >= 3 else {
            throw AppTerminalError("Expected one deployed image digest")
        }
        let digest = String(rows[0][2])
        guard digest.range(of: #"^sha256:[0-9a-f]{64}$"#, options: .regularExpression) != nil else {
            throw AppTerminalError("Malformed deployed manifest digest")
        }
        return digest
    }

    /// Check the exact containerd content bytes, including any final newline.
    static func requireManifestBytes(
        _ cli: WendyE2ESession,
        bytes: Data,
        digest: String
    ) async throws {
        #if os(macOS) || os(Linux)
            #if os(macOS)
                let args = ["shasum", "-a", "256"]
            #else
                let args = ["sha256sum"]
            #endif
            try await cli.withProcess(
                executable: "/usr/bin/env",
                arguments: args,
                timeoutSeconds: 10
            ) { checksum in
                try await checksum.write(Array(bytes), deadline: .now + .seconds(5))
                try await checksum.closeStdin()
                let exit = try await checksum.wait(deadline: .now + .seconds(5))
                let output = try await checksum.stdoutSnapshot()
                guard exit.isSuccess, try await checksum.stderrSnapshot().isEmpty,
                    Data(output) == Data((String(digest.dropFirst("sha256:".count)) + "  -\n").utf8)
                else {
                    throw AppTerminalError(
                        "Containerd content bytes differ from the deployed digest"
                    )
                }
            }
        #else
            throw AppTerminalError("A local POSIX containerd fixture is required")
        #endif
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
        let identity = pidAndStart.split(whereSeparator: \.isWhitespace)
        let pid = try #require(identity.count == 2 ? Int(identity[0]) : nil)
        let birth = try #require(UInt64(identity[1]))
        let root = URL(fileURLWithPath: "/proc/\(pid)/root/app")
        try #require(
            try Data(contentsOf: root.appendingPathComponent("release.txt")) == Data(release.utf8)
        )
        let ctr = HTTPAppFixture.managedContainerd
        let image = try await ComposeBuildArguments.output(cli, ctr + ["containers", "info", id])
        let table = try await ComposeBuildArguments.output(cli, ctr + ["images", "ls"])
        let digest = try Self.deployedManifest(app: id, container: Data(image.utf8), images: table)
        let manifest = try await ComposeBuildArguments.output(
            cli,
            ctr + ["content", "get", digest]
        )
        try await Self.requireManifestBytes(cli, bytes: Data(manifest.utf8), digest: digest)
        try #require(try HTTPAppFixture.taskStartTicks(pid) == birth)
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
            image: digest
        )
    }
}
