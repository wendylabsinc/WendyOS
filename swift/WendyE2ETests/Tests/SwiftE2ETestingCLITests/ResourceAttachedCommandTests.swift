#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct ResourceAttachedCommandTests {
        @Test func attachedReceiptRequiresTheOriginalDirectoryOwnerAndLeader() async throws {
            let fm = FileManager.default
            let home = fm.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            let work = home.appendingPathComponent("work")
            try fm.createDirectory(at: work, withIntermediateDirectories: true)
            defer { do { try fm.removeItem(at: home) } catch { Issue.record(error) } }
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let cli = try await WendyE2ESession.begin(for: .current, workingDirectory: work.path)
            let app = "e2e-res-" + UUID().uuidString.lowercased()
            let args = [
                "python-resources", app, "192.0.2.44:50051", String(repeating: "a", count: 32),
                home.path, #"["192.0.2.44"]"#,
            ]
            let nonce = UUID().uuidString.lowercased()
            let run = work.appendingPathComponent(app).appendingPathComponent("run-" + nonce)
            func invoke(
                _ action: String,
                _ extra: [String] = []
            ) async throws -> WendyE2EShellResult {
                try await cli.run(
                    executable: tool.path,
                    arguments: ["_resource-files", action] + args + extra,
                    environment: ["HOME": home.path, "PATH": home.path + ":/usr/bin:/bin"],
                    timeoutSeconds: 12
                )
            }
            // Failed source copy still publishes a real owner receipt for teardown.
            try #require(try await invoke("prepare").status.isFailure)
            let identity = try await invoke("attached", ["acquire", nonce])
            try identity.requireSuccess()
            let key = identity.stdout.trimmingCharacters(in: .newlines)
            let stub = home.appendingPathComponent("wendy")
            try Data("#!/bin/sh\nprintf stream; printf diagnostic >&2; exit 23\n".utf8).write(
                to: stub
            )
            try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: stub.path)
            let started = ["launch", nonce, key]
            #expect(try await invoke("attached", ["launch", nonce, key + "0"]).status.isFailure)
            try await invoke("attached", started).requireSuccess()
            #expect(try await invoke("attached", started).status.isFailure)
            let pid = try String(contentsOf: run.appendingPathComponent("started"), encoding: .utf8)
            let collect = ["collect", nonce, key, pid]
            let result = try await invoke("attached", collect)
            #expect(result.status.exitCode == 1 && result.stdout == "stream")
            #expect(result.stderr.contains("diagnostic") && result.stderr.contains("exit 23"))
            #expect(result.stderr.hasSuffix("run-\(nonce)=drained\n"))
            let exitFile = run.appendingPathComponent("exit")
            let originalExit = try Data(contentsOf: exitFile)
            let altered = String(decoding: originalExit, as: UTF8.self).replacingOccurrences(
                of: "\"code\":23",
                with: "\"code\":23.0"
            )
            try #require(Data(altered.utf8) != originalExit)
            try Data(altered.utf8).write(to: exitFile)
            let fractional = try await invoke("attached", collect)
            #expect(fractional.status.isFailure && !fractional.stderr.contains("=drained"))
            try originalExit.write(to: exitFile)
            for name in ["operation", "started", "exit"] {
                let file = run.appendingPathComponent(name)
                let saved = try Data(contentsOf: file)
                try Data("{}".utf8).write(to: file)
                let invalid = try await invoke("attached", collect)
                #expect(invalid.status.isFailure && !invalid.stderr.contains("=drained"))
                try saved.write(to: file)
            }
            try await invoke("release").requireSuccess()
            try await cli.end()
        }
    }
#endif
