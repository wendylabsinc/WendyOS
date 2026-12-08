#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    struct RemoteResourceFilesTests {
        @Test(arguments: ["python-resources", "python-multiservice-resources"])
        func partialPrepareRetainsOnlyTheMatchingClaim(name: String) async throws {
            let home = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(at: home, withIntermediateDirectories: false)
            defer {
                do { try FileManager.default.removeItem(at: home) } catch { Issue.record(error) }
            }
            let work = home.appendingPathComponent("work")
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: work.path,
                env: ["HOME": home.path, "WENDY_AGENT_SOCKET": ""]
            )
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            let app = "e2e-res-" + UUID().uuidString.lowercased()
            let owner = String(repeating: "a", count: 32)
            func operation(
                _ action: String,
                pin: String = #"["::c000:22c"]"#,
                token: String? = nil
            ) async throws -> WendyE2EShellResult {
                try await cli.run(
                    executable: tool.path,
                    arguments: [
                        "_resource-files", action, name, app, "::192.0.2.44", token ?? owner,
                        home.path,
                    ] + (action == "target" ? [] : [pin]),
                    timeoutSeconds: 10
                )
            }
            let target = try await operation("target")
            try target.requireSuccess()
            #expect(target.stdout == #"["::c000:22c"]"# + "\n")
            let receipt = work.appendingPathComponent(app + "/owner.json")
            for changed in ["[]", #"["::2"]"#] {
                #expect(try await operation("prepare", pin: changed).status.isFailure)
                #expect(
                    !FileManager.default.fileExists(
                        atPath: receipt.deletingLastPathComponent().path
                    )
                )
            }
            #expect(try await operation("prepare").status.isFailure)  // No fixture checkout in HOME.
            let initial = try Data(contentsOf: receipt)
            #expect(try await operation("authorize").stdout == "owned\n")
            #expect(
                try await operation("authorize", token: String(repeating: "b", count: 32)).stdout
                    == "unclaimed\n"
            )
            #expect(try await operation("release", pin: #"["::2"]"#).status.isFailure)
            #expect(try Data(contentsOf: receipt) == initial)
            try await operation("cleanup").requireSuccess()
            try await operation("release").requireSuccess()
            #expect(
                !FileManager.default.fileExists(atPath: receipt.deletingLastPathComponent().path)
            )
            try await cli.end()
        }

        @Test(arguments: [0, 23])
        func removeChecksReceiptBeforeCallingTheScopedCLI(status: Int) async throws {
            let fm = FileManager.default
            let home = fm.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try fm.createDirectory(at: home, withIntermediateDirectories: false)
            defer {
                do { try fm.removeItem(at: home) } catch { Issue.record(error) }
            }
            let work = home.appendingPathComponent("work")
            let app = "e2e-res-" + UUID().uuidString.lowercased()
            let dir = work.appendingPathComponent(app)
            try fm.createDirectory(at: dir, withIntermediateDirectories: true)
            let owner = String(repeating: "b", count: 32)
            let name = "python-resources"
            let selector = "192.0.2.44:50051"
            let expected = ["192.0.2.44"]
            let receipt: [String: Any] = [
                "token": owner, "target": [app, name, selector, false, expected] as [Any],
            ]
            try JSONSerialization.data(withJSONObject: receipt).write(
                to: dir.appendingPathComponent("owner.json")
            )
            let stub = home.appendingPathComponent("wendy")
            let program = """
                #!/bin/sh
                printf '%s\\n' "$@" > "$HOME/argv"
                printf '%s|%s' "$NO_COLOR" "$WENDY_RUN_NO_CLOUD_FALLBACK"
                printf 'removal diagnostic' >&2
                exit "\(status)"
                """
            try Data(program.utf8).write(to: stub)
            try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: stub.path)
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: work.path,
                env: [
                    "HOME": home.path, "PATH": home.path + ":/usr/bin:/bin",
                    "WENDY_AGENT_SOCKET": "",
                ]
            )
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            func remove(
                _ token: String,
                pin: String,
                nonce: String
            ) async throws -> WendyE2EShellResult {
                try await cli.run(
                    executable: tool.path,
                    arguments: [
                        "_resource-files", "remove", name, app, selector, token, home.path, pin,
                        nonce,
                    ],
                    timeoutSeconds: 10
                )
            }
            let pin = #"["192.0.2.44"]"#
            let nonce = UUID().uuidString.lowercased()
            let argv = home.appendingPathComponent("argv")
            for (token, address) in [(String(repeating: "a", count: 32), pin), (owner, "[]")] {
                let refusal = try await remove(token, pin: address, nonce: nonce)
                #expect(refusal.status.isFailure)
                #expect(!fm.fileExists(atPath: argv.path))
                #expect(!fm.fileExists(atPath: dir.appendingPathComponent("remove-" + nonce).path))
            }
            let result = try await remove(owner, pin: pin, nonce: nonce)
            #expect(result.status.exitCode == (status == 0 ? 0 : 1))
            #expect(result.stdout == "1|1")
            #expect(result.stderr.hasPrefix("removal diagnostic"))
            #expect(result.stderr.hasSuffix("\nresource-remove-\(nonce)=complete\n"))
            #expect(
                try String(contentsOf: argv, encoding: .utf8).components(separatedBy: "\n") == [
                    "--json", "--device", selector, "device", "apps", "remove", app, "--force",
                    "--cleanup", "",
                ]
            )
            try fm.removeItem(at: argv)
            #expect(try await remove(owner, pin: pin, nonce: nonce).status.isFailure)
            #expect(!fm.fileExists(atPath: argv.path))
            try await cli.end()
        }

        @Test func requiresMatchingExitAndFinalTargetRecord() async throws {
            let cli = try await WendyE2ESession.begin(for: .current)
            for (output, status, complete) in [
                ("", 0, false), ("reply=0", 0, false), ("\nother=0\n", 0, false),
                ("\nreply=0\nmore", 0, false), ("\nreply=0\n", 1, false),
                ("\nreply=255\n", 255, false), ("\nreply=137\n", 137, false),
                ("detail\n\nreply=1\n", 1, true), ("\nreply=0\n", 0, true),
            ] {
                let r = try await cli.run(
                    executable: "/bin/sh",
                    arguments: [
                        "-c", #"printf '%s' "$1" >&2; exit "$2""#, "probe", output, String(status),
                    ],
                    timeoutSeconds: 5
                )
                #expect(RemoteResourceFiles.completed(r, marker: "reply") == complete)
            }
            try await cli.end()
        }
    }
#endif
