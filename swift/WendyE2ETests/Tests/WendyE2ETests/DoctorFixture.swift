import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

enum DoctorFixture {
    static func exercise(_ cli: WendyE2ESession, app: String) async throws {
        try HTTPDockerSocket.requireLocalPeer(cli)
        #if os(Linux) || os(macOS)
            guard app.hasPrefix("e2e-"), let id = UUID(uuidString: String(app.dropFirst(4))),
                app == "e2e-" + id.uuidString.lowercased(),
                let work = cli.workingDirectory, let home = cli.env["HOME"], work == home + "/work"
            else { throw AppTerminalError("Expected the scenario-owned Compose project") }
            let project = URL(fileURLWithPath: work).appendingPathComponent(app)
            let root = URL(fileURLWithPath: home).appendingPathComponent(
                "doctor-" + UUID().uuidString
            )
            guard mkdir(root.path, 0o700) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            do {
                try await phases(cli, project: project, root: root)
            } catch let primary {
                do { try FileManager.default.removeItem(at: root) } catch {
                    throw AppTerminalError(
                        "Doctor failed: \(primary); fixture cleanup failed: \(error)"
                    )
                }
                throw primary
            }
            try FileManager.default.removeItem(at: root)
        #endif
    }

    #if os(Linux) || os(macOS)
        private static func phases(_ cli: WendyE2ESession, project: URL, root: URL) async throws {
            let fm = FileManager.default
            let marker = "doctor-" + UUID().uuidString
            let hook = root.appendingPathComponent(marker)
            let config = root.appendingPathComponent("config")
            let docker = root.appendingPathComponent("docker")
            for dir in [config, docker] {
                try fm.createDirectory(
                    at: dir,
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
            }
            let manifest = project.appendingPathComponent("wendy.json")
            let original = try Data(contentsOf: manifest)
            var json = try WendyFixtureJSON.object(original)
            guard json["appId"] as? String == project.lastPathComponent, json["hooks"] == nil else {
                throw AppTerminalError("Unexpected original Compose manifest")
            }
            json["hooks"] = ["postStart": ["cli": "touch " + HTTPAppFixture.quote(hook.path)]]
            let healthy = try JSONSerialization.data(withJSONObject: json)
            let configBytes = try JSONSerialization.data(withJSONObject: ["doctorControl": marker])
            try configBytes.write(to: config.appendingPathComponent("config.json"))
            let socket = "unix:///run/docker.sock"
            let missing = root.appendingPathComponent("disconnected.sock")
            let sensitive = [
                marker, project.lastPathComponent, project.path, root.path, "127.0.0.1",
                "/run/docker.sock",
            ]

            // env inherits the session's CLI PATH, isolated HOME and active coverage interval.
            func run(
                _ args: [String],
                configPath: String = config.path,
                host: String = socket,
                timeout: Int
            ) async throws -> WendyE2EShellResult {
                try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: [
                        "-u", "DOCKER_CONTEXT", "-u", "DOCKER_TLS_VERIFY", "-u", "DOCKER_CERT_PATH",
                        "WENDY_CONFIG_DIR=" + configPath, "DOCKER_CONFIG=" + docker.path,
                        "DOCKER_HOST=" + host,
                        "WENDY_RUN_NO_CLOUD_FALLBACK=1", "WENDY_ANALYTICS=false",
                    ] + args,
                    timeoutSeconds: timeout,
                    requireUTF8: true,
                    recording: .privateCommand
                )
            }
            func inventory() async throws -> [[String]] {
                var lists = [[String]]()
                for args in [
                    ["ps", "-a", "--no-trunc", "--format", "{{.ID}} {{.Names}} {{.State}}"],
                    [
                        "image", "ls", "-a", "--no-trunc", "--format",
                        "{{.Repository}}:{{.Tag}} {{.ID}}",
                    ],
                    ["volume", "ls", "-q"],
                    ["network", "ls", "--no-trunc", "--format", "{{.ID}} {{.Name}}"],
                ] {
                    let result = try await run(["docker"] + args, timeout: 8)
                    guard result.status.exitCode == 0 else {
                        throw AppTerminalError("Docker inventory failed")
                    }
                    lists.append(
                        result.stdout.split(whereSeparator: \.isNewline).map(String.init).sorted()
                    )
                }
                return lists
            }

            let result = try await run(
                ["wendy", "--version"],
                configPath: root.appendingPathComponent("version").path,
                timeout: 8
            )
            let line = result.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            guard result.status.exitCode == 0, line.hasPrefix("wendy version ") else {
                throw AppTerminalError("Cannot establish CLI version")
            }
            let version = String(line.dropFirst("wendy version ".count))
            #if arch(arm64)
                let arch = "arm64"
            #elseif arch(x86_64)
                let arch = "amd64"
            #else
                throw AppTerminalError("Unsupported doctor fixture architecture")
            #endif
            let before = try await inventory()
            print("Initial Docker inventory (containers, images, volumes, networks): \(before)")
            let workspace = try await FirstAppWorkspace.snapshot(cli)
            func diagnose(
                _ phase: DoctorPhase,
                endpoint: String = HTTPAppFixture.managedSelector,
                dockerHost: String = socket
            ) async throws {
                let inputs = try await FirstAppWorkspace.snapshot(cli)
                var args = [
                    "wendy", "--json=false", "--device", endpoint, "doctor", "--project",
                    project.path,
                ]
                if phase != .human { args.append("--report") }
                if phase == .deadline { args += ["--timeout", "1ns"] }
                let result = try await run(
                    args,
                    host: dockerHost,
                    timeout: phase == .deadline ? 5 : 25
                )
                guard !sensitive.contains(where: (result.stdout + result.stderr).contains)
                else {
                    throw AppTerminalError("\(phase): doctor disclosed private fixture details")
                }
                guard result.status.exitCode == phase.exit, !result.timedOut
                else { throw AppTerminalError("\(phase): unexpected doctor exit \(result.status)") }
                try phase.check(
                    result.stdout,
                    version: version,
                    arch: arch,
                    privateValues: sensitive
                )
                cli.recorder?.record(
                    session: cli,
                    command: "wendy doctor (\(phase.rawValue))",
                    processID: result.processID,
                    status: result.status.description,
                    duration: result.duration,
                    standardOutput: result.stdout,
                    standardError: result.stderr,
                    harnessPrefix: [],
                    scriptShellName: "sh",
                    omitDetails: true
                )
                guard try await FirstAppWorkspace.snapshot(cli) == inputs,
                    try fm.contentsOfDirectory(atPath: config.path) == ["config.json"],
                    try AppsFixtureFiles.withDirectory(
                        cli,
                        path: config.path,
                        { try $0.read("config.json") }
                    ) == configBytes,
                    !fm.fileExists(atPath: hook.path)
                else {
                    throw AppTerminalError(
                        "\(phase): doctor changed the project, config or hook marker"
                    )
                }
            }

            do {
                try healthy.write(to: manifest)
                try await diagnose(.healthy)
                try Data(("{\"" + marker + "\":").utf8).write(to: manifest)
                try await diagnose(.manifest)
                try healthy.write(to: manifest)
                try await withRefusedEndpoint { try await diagnose(.endpoint, endpoint: $0) }
                guard !fm.fileExists(atPath: missing.path) else {
                    throw AppTerminalError("Docker control socket exists")
                }
                try await diagnose(.docker, dockerHost: "unix://" + missing.path)
                try await diagnose(.deadline)
                try await diagnose(.recovered)
                try await diagnose(.human)
                let after = try await inventory()
                print("Final Docker inventory (containers, images, volumes, networks): \(after)")
                guard after == before else {
                    throw AppTerminalError("Doctor changed Docker inventory")
                }
            } catch let primary {
                do { try original.write(to: manifest) } catch {
                    throw AppTerminalError(
                        "Doctor failed: \(primary); manifest restoration failed: \(error)"
                    )
                }
                throw primary
            }
            try original.write(to: manifest)
            guard try await FirstAppWorkspace.snapshot(cli) == workspace else {
                throw AppTerminalError("Project restoration failed")
            }
        }

        // Keep the address occupied without listening for the entire endpoint check.
        private static func withRefusedEndpoint(_ body: (String) async throws -> Void) async throws
        {
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue | SOCK_CLOEXEC.rawValue), 0)
            #else
                let fd = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            defer { _ = close(fd) }
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_addr.s_addr = UInt32(INADDR_LOOPBACK).bigEndian
            var size = socklen_t(MemoryLayout<sockaddr_in>.size)
            try withUnsafeMutablePointer(to: &address) { ptr in
                try ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    guard bind(fd, $0, size) == 0, getsockname(fd, $0, &size) == 0 else {
                        throw POSIXError(.init(rawValue: errno) ?? .EIO)
                    }
                }
            }
            try await body("127.0.0.1:\(UInt16(bigEndian: address.sin_port))")
        }
    #endif
}
