#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite
    struct FiniteAppStartControlTests {
        let container = "e2e-control_web"
        var create: String { "time +0000 UTC default /containers/create {\"id\":\"\(container)\"}" }
        var exit: String {
            "time +0000 UTC default /tasks/exit {\"id\":\"\(container)\",\"container_id\":\"\(container)\",\"pid\":42,\"exit_status\":23}"
        }

        @Test func splitAndCoalescedEvents() throws {
            var lines = FiniteAppStart.Lines()
            lines.append(Array(create.utf8))
            #expect(try lines.pop() == nil)
            lines.append(Array(("\n" + exit + "\n").utf8))
            let first = try #require(try lines.pop())
            #expect(
                try FiniteAppStart.Event(
                    line: first,
                    topic: "/containers/create",
                    container: container
                ).pid == nil
            )
            let second = try #require(try lines.pop())
            let event = try FiniteAppStart.Event(
                line: second,
                topic: "/tasks/exit",
                container: container
            )
            #expect(event.pid == 42 && event.exitCode == 23)
            #expect(try lines.pop() == nil)
            for text in [
                exit.replacingOccurrences(of: "default /", with: "elsewhere /"),
                exit.replacingOccurrences(of: "/tasks/exit", with: "/tasks/delete"),
                exit.replacingOccurrences(of: #""id":"e2e-control_web""#, with: #""id":"exec""#),
                exit.replacingOccurrences(
                    of: #""container_id":"e2e-control_web""#,
                    with: #""container_id":"peer_web""#
                ),
                exit.replacingOccurrences(of: "42", with: "0"),
                exit.replacingOccurrences(of: "42", with: "true"),
                exit.replacingOccurrences(of: "42", with: "42.5"),
                exit.replacingOccurrences(of: "23", with: "0"),
            ] {
                #expect(throws: (any Error).self) {
                    try FiniteAppStart.Event(line: text, topic: "/tasks/exit", container: container)
                }
            }
        }

        @Test func inventoryAndAttachedStreams() throws {
            let fixture = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector,
                mode: .prebuiltCompose,
                managedPort: 13001
            )
            let app = fixture.app
            let row: [String: Any] = [
                "name": app, "runningState": "STOPPED",
                "services": [["name": "web", "runningState": "STOPPED"]],
            ]
            func listing(_ rows: [[String: Any]]) throws -> Data {
                try JSONSerialization.data(withJSONObject: rows)
            }
            try FiniteAppStart.stopped(listing([row]), app: app, afterExit: false)
            let stopped = row.merging(["exitCode": 23, "terminationReason": "crashed"]) { _, rhs in
                rhs
            }
            try FiniteAppStart.stopped(listing([stopped]), app: app, afterExit: true)
            for bad in [
                stopped, row.merging(["exitCode": NSNull()]) { _, rhs in rhs },
                row.merging(["services": []]) { _, rhs in rhs },
                row.merging(["services": [["name": "peer", "runningState": "STOPPED"]]]) { _, rhs in
                    rhs
                },
            ] {
                #expect(throws: AppTerminalError.self) {
                    try FiniteAppStart.stopped(listing([bad]), app: app, afterExit: false)
                }
            }
            #expect(throws: AppTerminalError.self) {
                try FiniteAppStart.stopped(listing([row, row]), app: app, afterExit: false)
            }
            #expect(throws: AppTerminalError.self) {
                try FiniteAppStart.stopped(listing([row]), app: app, afterExit: true)
            }
            let stdout =
                #"{"app":"\#(app)","action":"start","status":"stopped","terminationReason":"crashed","exitCode":23}"#
            let markers = "stderr " + app + "\nstdout " + app + "\n"
            try FiniteAppStart.checkStart(stdout: stdout, stderr: markers, app: fixture)
            for diagnostics in [
                "stdout " + app, markers + "stdout " + app + "\n", markers + "unknown warning\n",
            ] {
                #expect(throws: AppTerminalError.self) {
                    try FiniteAppStart.checkStart(stdout: stdout, stderr: diagnostics, app: fixture)
                }
            }
            for bad in [
                stdout + stdout, stdout.replacingOccurrences(of: "23", with: "0"),
                stdout.replacingOccurrences(of: "crashed", with: "normal"),
                stdout.replacingOccurrences(of: "stopped", with: "running"),
            ] {
                #expect(throws: (any Error).self) {
                    try FiniteAppStart.checkStart(stdout: bad, stderr: markers, app: fixture)
                }
            }
        }

        @Test func observerClosesOrTimesOut() async throws {
            let session = try await WendyE2ESession.begin(for: .current)
            for script in ["printf partial", "exec sleep 10"] {
                try await session.withProcess(
                    executable: "/bin/sh",
                    arguments: ["-c", script],
                    timeoutSeconds: 4
                ) { process in
                    var lines = FiniteAppStart.Lines()
                    await #expect(throws: (any Error).self) {
                        _ = try await lines.next(
                            process,
                            topic: "/tasks/exit",
                            container: self.container,
                            deadline: .now.advanced(by: .milliseconds(200))
                        )
                    }
                }
            }
            let failed = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", "exit 7"],
                timeoutSeconds: 4,
                requireUTF8: true
            )
            #expect(failed.status.exitCode == 7)
            #expect(throws: (any Error).self) { try failed.requireSuccess() }
        }

        @Test(.enabled(if: WendyE2EEnvironment.cliBinDirectory != nil, "Requires Wendy CLI"))
        func finiteProjectParsesWithCLI() async throws {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? FileManager.default.removeItem(at: root) }
            let config = [
                "services": [
                    "web": ["image": HTTPAppFixture.prebuiltImage, "network_mode": "host"]
                ]
            ]
            let file = root.appendingPathComponent("compose.yml")
            try JSONSerialization.data(withJSONObject: config, options: .withoutEscapingSlashes)
                .write(to: file)
            try FiniteAppStart.prepare(root, app: "fixture")
            let session = try await WendyE2ESession.begin(for: .current)
            let binary = URL(fileURLWithPath: try #require(WendyE2EEnvironment.cliBinDirectory))
                .appendingPathComponent("wendy").path
            let result = try await session.run(
                executable: "/usr/bin/env",
                arguments: [
                    "HOME=" + root.path, "WENDY_CONFIG_DIR=" + root.path + "/config",
                    "WENDY_SECRET_STORE=file", "WENDY_NO_UPDATE_CHECK=1", "WENDY_ANALYTICS=false",
                    binary, "--json", "project", "validate", root.path,
                ],
                timeoutSeconds: 10,
                requireUTF8: true
            )
            try result.requireSuccess()
            let yaml =
                try JSONSerialization.jsonObject(with: Data(contentsOf: file)) as? [String: Any]
            let services = try #require(yaml?["services"] as? [String: [String: Any]])
            #expect(services["web"]?["image"] as? String == HTTPAppFixture.prebuiltImage)
            #expect(
                services["web"]?["command"] as? [String] == [
                    "python3", "-u", "-c", FiniteAppStart.payload,
                ]
            )
        }

        @Test func subscriptionScopes() throws {
            let args = FiniteAppStart.subscription(for: container)
            #expect(
                args == [
                    "ctr", "--address", "/run/containerd/containerd.sock", "-n", "default",
                    "events",
                    #"namespace==default,topic=="/containers/create",event.id==e2e-control_web"#,
                    #"namespace==default,topic=="/tasks/exit",event.id==e2e-control_web"#,
                ]
            )
            print(
                "Finite task event filters "
                    + String(
                        decoding: try JSONEncoder().encode(Array(args.suffix(2))),
                        as: UTF8.self
                    )
            )
        }
    }
#endif
