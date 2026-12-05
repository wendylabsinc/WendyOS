#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    @Suite(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_CONTROL_CLI"] != nil))
    struct LANNoCloudControls {
        private func temporaryRoot() throws -> URL {
            let url = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: url,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            return url
        }

        // Hold both direct Agent routes without listening. The CLI also tries TLS on port + 1.
        private func boundPort(_ port: UInt16) throws -> (fd: Int32, port: UInt16) {
            #if os(Linux)
                let fd = socket(AF_INET, Int32(SOCK_STREAM.rawValue), 0)
            #else
                let fd = socket(AF_INET, SOCK_STREAM, 0)
            #endif
            guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            do {
                guard fcntl(fd, F_SETFD, FD_CLOEXEC) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                var address = sockaddr_in()
                address.sin_family = sa_family_t(AF_INET)
                address.sin_port = port.bigEndian
                address.sin_addr.s_addr = inet_addr("127.0.0.1")
                var size = socklen_t(MemoryLayout<sockaddr_in>.size)
                try withUnsafeMutablePointer(to: &address) { ptr in
                    try ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        guard bind(fd, $0, size) == 0, getsockname(fd, $0, &size) == 0 else {
                            throw POSIXError(.init(rawValue: errno) ?? .EIO)
                        }
                    }
                }
                return (fd, UInt16(bigEndian: address.sin_port))
            } catch {
                _ = close(fd)
                throw error
            }
        }

        private func agentPair() throws -> (Int32, Int32, UInt16) {
            for _ in 0..<32 {
                let first = try boundPort(0)
                guard first.port < UInt16.max else {
                    _ = close(first.fd)
                    continue
                }
                do { return (first.fd, try boundPort(first.port + 1).fd, first.port) } catch let
                    error as POSIXError where error.code == .EADDRINUSE
                { _ = close(first.fd) } catch {
                    _ = close(first.fd)
                    throw error
                }
            }
            throw POSIXError(.EADDRINUSE)
        }

        @Test func explicitCloudSelectorRefusedBeforeSetupAndInventory() async throws {
            let root = try temporaryRoot()
            defer { try? FileManager.default.removeItem(at: root) }
            let cloud = try WendyE2ETCPConnectionObserver()
            defer { cloud.close() }
            let port = try #require(UInt16(cloud.endpoint.split(separator: ":").last ?? ""))
            let selector = "cloud://" + cloud.endpoint + "/tenant/synthetic/asset/synthetic"
            let spy = root.appendingPathComponent("wendy")
            let marker = root.appendingPathComponent("invoked")
            try Data(
                """
                #!/bin/sh
                echo invoked >> \(LocalCLIAssertions.quote(marker.path))
                exec nc -z -w 1 127.0.0.1 \(port)
                """.utf8
            ).write(to: spy, options: .withoutOverwriting)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700],
                ofItemAtPath: spy.path
            )
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path,
                env: ["HOME": root.path, "PATH": root.path + ":/usr/bin:/bin"]
            )
            #expect(throws: HTTPAppFixture.InvalidLANDevice.self) {
                _ = try HTTPAppFixture.scenario(device: selector)
            }
            await #expect(throws: HTTPAppFixture.InvalidLANDevice.self) {
                try await HTTPAppFixture.withProject(cli: cli, deviceAddress: selector) { _ in
                    Issue.record("Explicit Cloud selector reached project setup")
                }
            }
            try #require(!FileManager.default.fileExists(atPath: marker.path))
            try #require(try cloud.drain() == 0)
            // Use the fixture's command lookup so this proves the spy would actually run.
            try await cli.sh("wendy") { try $0.requireSuccess() }
            #expect(try String(contentsOf: marker, encoding: .utf8) == "invoked\n")
            #expect(try cloud.drain() == 1)
            try await cli.end()
        }

        @Test
        func sevenGuardedCallsAndUnguardedContact() async throws {
            let binary = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_CONTROL_CLI"])
            try #require(
                binary.hasPrefix("/") && FileManager.default.isExecutableFile(atPath: binary)
            )
            let root = try temporaryRoot()
            defer { try? FileManager.default.removeItem(at: root) }
            let home = root.appendingPathComponent("cli/home")
            let config = home.appendingPathComponent(".wendy")
            try FileManager.default.createDirectory(
                at: config,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
            let (plain, tls, port) = try agentPair()
            defer {
                _ = close(plain)
                _ = close(tls)
            }
            let cloud = try WendyE2ETCPConnectionObserver()
            defer { cloud.close() }
            let project = home.appendingPathComponent("e2e-offline")
            try FileManager.default.createDirectory(at: project, withIntermediateDirectories: false)
            let compose = ["services": ["web": ["image": HTTPAppFixture.prebuiltImage]]]
            try JSONEncoder().encode(compose).write(
                to: project.appendingPathComponent("compose.yml")
            )
            let env = [
                "HOME": home.path, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
                "WENDY_CONFIG_DIR": config.path,
                "WENDY_SECRET_STORE": "file", "WENDY_ANALYTICS": "false",
                "WENDY_NO_UPDATE_CHECK": "1", "WENDY_AGENT_SOCKET": "",
            ]
            let tenant = "11111111-1111-4111-8111-111111111111"
            let asset = "22222222-2222-4222-8222-222222222222"
            let principal = "spiffe://wendy.sh/tenant/" + tenant + "/operator/synthetic"
            try await WendyE2ESession.with(.current) { cli in
                let key = root.appendingPathComponent("key.pem")
                let cert = root.appendingPathComponent("cert.pem")
                let created = try await cli.run(
                    executable: "openssl",
                    arguments: [
                        "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj",
                        "/CN=e2e-offline", "-addext", "subjectAltName=URI:" + principal, "-keyout",
                        key.path, "-out", cert.path,
                    ],
                    timeoutSeconds: 10,
                    recording: .privateCommand
                )
                try created.requireSuccess()
                let held: [String: Any] = [
                    "principalUri": principal, "organizationId": 0, "userId": "synthetic",
                    "pemCertificate": try String(contentsOf: cert, encoding: .utf8),
                    "pemPrivateKey": try String(contentsOf: key, encoding: .utf8),
                ]
                let input: [String: Any] = [
                    "currentContext": "synthetic",
                    "auth": [
                        ["name": "synthetic", "cloudGRPC": cloud.endpoint, "certificates": [held]]
                    ],
                    "devicePins": [
                        "127.0.0.1": [
                            "cloudGRPC": cloud.endpoint, "assetId": asset,
                            "principal": "spiffe://wendy.sh/tenant/" + tenant + "/device/" + asset,
                        ]
                    ],
                ]
                try JSONSerialization.data(withJSONObject: input).write(
                    to: config.appendingPathComponent("config.json")
                )
                try await LANHeldCertificate.prepare(
                    cli,
                    home: home,
                    override: config.path,
                    socket: "",
                    timeout: "300"
                )
                let commands = [
                    ["run", "--prefix", project.path, "--skip-cloud-registration", "--detach"],
                    ["device", "apps", "list"],
                    ["device", "logs", "--app", "e2e-missing", "--tail", "1", "--no-follow"],
                    ["device", "apps", "start", "e2e-missing", "--detach"],
                    ["device", "apps", "stop", "e2e-missing"],
                    ["device", "apps", "remove", "e2e-missing", "--force"],
                    ["device", "info", "--read-only"],
                ]
                let target = ["--json", "--device", "127.0.0.1:" + String(port)]
                for command in commands {
                    let result = try await cli.run(
                        executable: binary,
                        arguments: target + command,
                        environment: env.merging(["WENDY_RUN_NO_CLOUD_FALLBACK": "1"]) { _, rhs in
                            rhs
                        },
                        timeoutSeconds: 12,
                        recording: .privateCommand
                    )
                    try #require(!result.timedOut && result.status.exitCode.map { $0 != 0 } == true)
                    let contacts = try cloud.drain()
                    print(
                        "Guarded "
                            + command.prefix(command[0] == "device" ? 3 : 1).joined(separator: " ")
                            + " contacts=\(contacts)"
                    )
                    try #require(
                        contacts == 0,
                        "Guarded command contacted Cloud: \(command.first ?? "")"
                    )
                }
                async let positive = cli.run(
                    executable: binary,
                    arguments: target + commands[0],
                    environment: env.merging(["WENDY_RUN_NO_CLOUD_FALLBACK": "0"]) { _, rhs in rhs
                    },
                    timeoutSeconds: 12,
                    recording: .privateCommand
                )
                var contacts = 0
                let deadline = ContinuousClock.now.advanced(by: .seconds(12))
                while contacts == 0 && ContinuousClock.now < deadline {
                    contacts += try cloud.drain()
                    if contacts == 0 { try await Task.sleep(for: .milliseconds(20)) }
                }
                _ = try await positive
                contacts += try cloud.drain()
                print("Unguarded run contacts=\(contacts)")
                #expect(contacts == 1)
            }
        }
    }
#endif
