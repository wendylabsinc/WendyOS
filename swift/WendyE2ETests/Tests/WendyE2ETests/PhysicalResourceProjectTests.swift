import WendyE2EWorkspace

#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite struct PhysicalResourceProjectTests {
        @Test func resolvesEveryPhysicalAddressBeforeAcceptingTheSelector() throws {
            for target in [
                "localhost", "a.LOCALHOST.", "127.1", "127.0.0.2:50051", "0.0.0.0",
                "::", "[::1]:50051", "::ffff:127.0.0.2", "::ffff:0.0.0.0",
                "[2001:db8::1]:0", "192.0.2.1:65536", "[2001:db8::1]trailing", "192.0.2.1\0bad",
            ] {
                #expect(throws: PhysicalResourceTarget.Invalid.self) {
                    try PhysicalResourceTarget.addresses(target)
                }
            }
            #expect(try PhysicalResourceTarget.addresses("192.0.2.44:50051") == ["192.0.2.44"])
            #expect(try PhysicalResourceTarget.addresses("::ffff:192.0.2.44") == ["192.0.2.44"])
            #expect(try PhysicalResourceTarget.addresses("[2001:db8::1]:50051") == ["2001:db8::1"])
        }

        @Test(arguments: [0, 23])
        func ownsThePhysicalCommandAndReapsItsDescendants(code: Int) async throws {
            let fm = FileManager.default
            let root = fm.temporaryDirectory.resolvingSymlinksInPath().appendingPathComponent(
                UUID().uuidString
            )
            try fm.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? fm.removeItem(at: root) }
            let cliFile = root.appendingPathComponent("wendy")
            let script = """
                #!/bin/sh
                set -eu
                printf '%s\\n' "$@" > "$OBS/argv"
                printf '%s|%s' "$NO_COLOR" "$WENDY_RUN_NO_CLOUD_FALLBACK" > "$OBS/env"
                if test "$1" = run; then
                    sleep 60 </dev/null >/dev/null 2>&1 &
                    echo $! > "$OBS/pid"
                    echo payload
                    echo detail >&2
                    exit "$STATUS"
                fi
                """
            try Data(script.utf8).write(to: cliFile)
            try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: cliFile.path)
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path,
                env: [
                    "PATH": root.path + ":/usr/bin:/bin", "OBS": root.path, "STATUS": String(code),
                ]
            )
            let name = code == 0 ? "python-resources" : "python-multiservice-resources"
            let app = "e2e-res-" + UUID().uuidString.lowercased()
            let device = "192.0.2.44:50051"
            let repo = CLIAndAgentScenario.repositoryRootDirectoryURL()
            func project(_ selector: String) throws -> LocalResourceProject {
                try LocalResourceProject(
                    cli,
                    name: name,
                    app: app,
                    owner: String(repeating: "a", count: 32),
                    selector: selector,
                    root: repo.path,
                    managed: false
                )
            }
            let owned = try project(device)
            try owned.claim(cli)
            #expect(throws: (any Error).self) { try owned.claim(cli) }
            try await owned.prepare(cli)
            let other = try project("192.0.2.45")
            #expect(throws: AppTerminalError.self) { try other.release(cli) }
            let src = repo.appendingPathComponent(".github/ci-tests").appendingPathComponent(name)
            let dest = owned.work.appendingPathComponent("project")
            let manifest = "wendy.json"
            var expected = try #require(
                JSONSerialization.jsonObject(
                    with: Data(contentsOf: src.appendingPathComponent(manifest))
                ) as? [String: Any]
            )
            expected["appId"] = app
            let actual = try JSONSerialization.jsonObject(
                with: Data(contentsOf: dest.appendingPathComponent(manifest))
            )
            #expect(
                try JSONSerialization.data(withJSONObject: actual, options: .sortedKeys)
                    == JSONSerialization.data(withJSONObject: expected, options: .sortedKeys)
            )
            for file in try fm.subpathsOfDirectory(atPath: src.path) where file != "wendy.json" {
                var directory: ObjCBool = false
                guard
                    fm.fileExists(
                        atPath: src.appendingPathComponent(file).path,
                        isDirectory: &directory
                    ), !directory.boolValue
                else { continue }
                #expect(
                    try Data(contentsOf: src.appendingPathComponent(file))
                        == Data(contentsOf: dest.appendingPathComponent(file))
                )
            }
            func read(_ name: String) throws -> String {
                try String(contentsOf: root.appendingPathComponent(name), encoding: .utf8)
            }
            if code == 0 {
                let r = try await owned.run(cli)
                #expect(r.stdout == "payload\n" && r.stderr == "detail\n")
            } else {
                do {
                    _ = try await owned.run(cli)
                    Issue.record("Lost attached CLI failure")
                } catch WendyE2EMachineError.commandFailed(_, _, let status) {
                    #expect(status.exitCode == 23)
                }
            }
            let pid = try #require(Int32(try read("pid").trimmingCharacters(in: .newlines)))
            #expect(kill(pid, 0) == -1 && errno == ESRCH)
            #expect(
                try read("argv").split(separator: "\n").map(String.init) == [
                    "run", "--device", device, "--prefix", dest.path, "--no-restart",
                    "--skip-cloud-registration",
                ]
            )
            #expect(try read("env") == "1|1")
            try await owned.remove(cli)
            #expect(
                try read("argv").split(separator: "\n").map(String.init) == [
                    "--json", "--device", device, "device", "apps", "remove", app, "--force",
                    "--cleanup",
                ]
            )
            #expect(try read("env") == "1|1")
            try await owned.cleanUp(cli)
            try owned.release(cli)
            #expect(!fm.fileExists(atPath: owned.work.path))
        }
    }
#endif
