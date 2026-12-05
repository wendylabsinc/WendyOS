#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    import WendyE2EWorkspace

    @Suite struct FirstAppWorkspaceControlTests {
        private func isolated(
            env: [String: String] = [:],
            _ body: (URL, WendyE2ESession) async throws -> Void
        ) async throws {
            let home = FileManager.default.temporaryDirectory.appendingPathComponent(
                "first-app-workspace-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: home,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer {
                do { try FileManager.default.removeItem(at: home) } catch { Issue.record(error) }
            }
            let work = home.appendingPathComponent("work")
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: work.path,
                env: env.merging(["HOME": home.path]) { _, home in home }
            )
            try await body(home, cli)
            try await cli.end()
        }

        @Test(
            .enabled(if: WendyE2EEnvironment.coverage, "Requires the coverage-built Wendy CLI"),
            arguments: [false, true]
        )
        func localAuthoringChildWritesCountersOnlyWhenEnabled(optimizer: Bool) async throws {
            let bin = try #require(WendyE2EEnvironment.cliBinDirectory)
            try #require(FileManager.default.isExecutableFile(atPath: bin + "/wendy"))
            try await isolated(env: ["PATH": bin + ":/usr/bin:/bin", "GOCOVERDIR": ""]) {
                home,
                disabled in
                let counters = home.appendingPathComponent("native")
                try FileManager.default.createDirectory(
                    at: counters,
                    withIntermediateDirectories: false
                )
                var environment = disabled.env
                environment["GOCOVERDIR"] = counters.path
                let enabled = try await WendyE2ESession.begin(
                    for: .current,
                    workingDirectory: disabled.workingDirectory,
                    env: environment
                )
                var enabledFiles = Set<String>()
                for (child, covered) in [(enabled, true), (disabled, false)] {
                    let result: WendyE2EShellResult
                    if optimizer {
                        result = try await OptimizeFixture.run(child, ["--help"], exit: 0)
                    } else {
                        result = try await FirstAppFixture.run(child, ["init", "--help"])
                    }
                    try #require(result.status.exitCode == 0 && !result.timedOut)
                    #expect(
                        result.stdout.contains(optimizer ? "wendy project optimize" : "wendy init")
                    )
                    let names = Set(
                        try FileManager.default.contentsOfDirectory(atPath: counters.path)
                    )
                    if covered {
                        try #require(try WendyE2ECoverage.checkCLICounters(counters) == 1)
                        #expect(names.filter { $0.hasPrefix("covcounters.") }.count == 1)
                        #expect(!result.stderr.contains("GOCOVERDIR not set"))
                        enabledFiles = names
                    } else {
                        #expect(result.stderr.contains("GOCOVERDIR not set"))
                        #expect(names == enabledFiles)
                    }
                }
                try await enabled.end()
            }
        }

        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_FIRST_APP_REDIRECTED_HOME"]
                    != nil
            )
        )
        func provisionedSSHRefusesRedirectedWorkspace() async throws {
            let home = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_FIRST_APP_REDIRECTED_HOME"]
            )
            let machine = WendyE2EMachine.cli
            try #require(!machine.isLocal && (machine.os == .linux || machine.os == .macOS))
            let cli = try await WendyE2ESession.begin(
                for: machine,
                workingDirectory: home + "/work",
                env: ["HOME": home]
            )
            do {
                _ = try await FirstAppFixture.snapshot(cli)
                Issue.record("Accepted a redirected CLI workspace")
            } catch WendyE2EMachineError.commandFailed(_, _, let status) {
                #expect(status.exitCode == 1)
            }
            try await cli.end()
        }

        @Test(arguments: ["run", "optimize"], [false, true])
        func authoringToolDistinguishesTimeoutFromExit124(mode: String, timeout: Bool) async throws
        {
            try await isolated { home, cli in
                let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
                try await FirstAppWorkspace.change(
                    cli,
                    [
                        .text(
                            "wendy",
                            """
                            #!/bin/sh
                            if IFS= read -r line; then exit 6; fi
                                sleep 45 &
                                printf '%s' "$!" > "$HOME/owned-child-pid"
                            for arg do
                                if [ "$arg" = timeout ]; then printf partial; exec sleep 45; fi
                                printf '<%s>\\n' "$arg"
                            done
                            printf '%s\\n' "$WENDY_CONFIG_DIR" "$GOCOVERDIR" "${UNRELATED-missing}"
                            printf diagnostic >&2
                            exit 124

                            """
                        ),
                        .mode("wendy", 0o700),
                    ],
                    legacy: ""
                )
                let receipt = home.appendingPathComponent("optimizer-exit")
                try Data("stale".utf8).write(to: receipt)
                let arg = timeout ? "timeout" : "a ' quote $HOME"
                let work = try #require(cli.workingDirectory)
                let result = try await cli.run(
                    executable: tool.path,
                    arguments: ["_first-app-authoring", mode, arg],
                    environment: [
                        "HOME": home.path, "TMPDIR": home.path, "PATH": work + ":/usr/bin:/bin",
                        "GOCOVERDIR": home.path + "/counters", "UNRELATED": "must be filtered",
                    ],
                    timeoutSeconds: 30
                )
                let child = try String(
                    contentsOf: home.appendingPathComponent("owned-child-pid"),
                    encoding: .utf8
                )
                let pid = try #require(Int32(child))
                try #require(pid > 1)
                try await cli.sh("! kill -0 \(pid) 2>/dev/null")
                try #require(!result.timedOut)
                #expect(result.status.exitCode == (timeout && mode == "optimize" ? 1 : 124))
                if timeout {
                    #expect(result.stdout.isEmpty)
                    #expect(
                        result.stderr
                            == (mode == "optimize"
                                ? "Optimizer command timed out after 10 seconds\n"
                                : "FIRST_APP_COMMAND_TIMED_OUT")
                    )
                } else {
                    let prefix = mode == "optimize" ? "<project>\n<optimize>\n" : ""
                    #expect(
                        result.stdout == prefix + "<" + arg + ">\n" + home.path + "/.wendy\n"
                            + home.path + "/counters\nmissing\n"
                    )
                    #expect(result.stderr == "diagnostic")
                }
                if mode == "optimize" {
                    let cwd = try String(
                        contentsOf: home.appendingPathComponent("optimizer-directory"),
                        encoding: .utf8
                    )
                    let physical = try await cli.sh("/bin/pwd -P") { result in
                        try result.requireSuccess()
                        return result.stdout.trimmingCharacters(in: .newlines)
                    }
                    #expect(cwd == physical)
                    if timeout {
                        #expect(!FileManager.default.fileExists(atPath: receipt.path))
                    } else {
                        #expect(try String(contentsOf: receipt, encoding: .utf8) == "124")
                    }
                } else {
                    #expect(try String(contentsOf: receipt, encoding: .utf8) == "stale")
                }
            }
        }

        @Test func workspaceEditsPreserveForeignHardLinkContents() async throws {
            try await isolated { home, cli in
                try await cli.sh(":")
                let foreign = home.appendingPathComponent("peer")
                let work = try #require(cli.workingDirectory)
                try Data("original".utf8).write(to: foreign)
                try FileManager.default.linkItem(
                    at: foreign,
                    to: URL(fileURLWithPath: work).appendingPathComponent("alias")
                )
                await #expect(throws: AppsFixtureFiles.Failure.self) {
                    try await FirstAppWorkspace.change(cli, [.text("alias", "changed")], legacy: "")
                }
                #expect(try Data(contentsOf: foreign) == Data("original".utf8))
            }
        }

        @Test func manifestModeObservesOnlyTheReferent() async throws {
            try await isolated { home, cli in
                let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                    .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
                func observe() async throws -> WendyE2EShellResult {
                    try await cli.run(
                        executable: tool.path,
                        arguments: ["_first-app-snapshot", "--manifest-mode"],
                        timeoutSeconds: 5
                    )
                }
                try await cli.sh(":")
                let work = home.appendingPathComponent("work")
                let target = work.appendingPathComponent("actual-manifest")
                let link = work.appendingPathComponent("wendy.json")
                let fm = FileManager.default
                try Data("{}".utf8).write(to: target)
                try fm.setAttributes([.posixPermissions: 0o640], ofItemAtPath: target.path)
                try fm.createSymbolicLink(atPath: link.path, withDestinationPath: "actual-manifest")
                let observed = try await observe()
                try observed.requireSuccess()
                #expect(observed.stdout == "416\n")
                try fm.removeItem(at: target)
                #expect(try await observe().status.isFailure)
                try fm.removeItem(at: link)
                #expect(try await observe().status.isFailure)
            }
        }

        @Test func snapshotRecordsModesLinksAndHashes() async throws {
            try await isolated { home, cli in
                try await FirstAppWorkspace.change(
                    cli,
                    [
                        .directory("empty"), .text(".hidden", "abc"), .mode(".hidden", 0o640),
                        .link("to-dir", to: "empty"), .link("dangling", to: "unwritten/雪"),
                        .link("outside", to: home.path),
                    ],
                    legacy: ""
                )
                let snapshot = try await FirstAppFixture.snapshot(cli)
                let tree = try FirstAppFixture.object(snapshot)
                #expect(
                    Set(tree.keys) == Set(["empty", ".hidden", "to-dir", "dangling", "outside"])
                )
                let file = try #require(tree[".hidden"] as? [Any])
                #expect(file.first as? Int == 0o640)
                #expect(
                    file.last as? [String] == [
                        "file", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
                    ]
                )
                for (name, value) in [
                    ("empty", ["directory"]), ("to-dir", ["link", "empty"]),
                    ("outside", ["link", home.path]), ("dangling", ["link", "unwritten/雪"]),
                ] {
                    #expect((tree[name] as? [Any])?.last as? [String] == value)
                }
                #expect(try await FirstAppFixture.snapshot(cli) == snapshot)
                try await FirstAppWorkspace.change(cli, [.text(".hidden", "abd")], legacy: "")
                #expect(try await FirstAppFixture.snapshot(cli) != snapshot)
                try await FirstAppWorkspace.change(cli, [.text(".hidden", "abc")], legacy: "")
                #expect(try await FirstAppFixture.snapshot(cli) == snapshot)
            }
        }

        @Test func snapshotDistinguishesLiteralSymlinkTargets() async throws {
            try await isolated { _, cli in
                let composed = "caf\u{e9}/\u{1f4c1}"
                let decomposed = "cafe\u{301}/\u{1f4c1}"
                try await FirstAppWorkspace.change(cli, [.link("alias", to: composed)], legacy: "")
                let before = try await FirstAppFixture.snapshot(cli)
                try await FirstAppWorkspace.change(
                    cli,
                    [.remove("alias"), .link("alias", to: decomposed)],
                    legacy: ""
                )
                let after = try await FirstAppFixture.snapshot(cli)
                #expect(before != after)
                let tree = try FirstAppFixture.object(after)
                let entry = try #require(tree["alias"] as? [Any])
                let target = try #require((entry.last as? [String])?.last)
                #expect(target.utf8.elementsEqual(decomposed.utf8))
            }
        }

        #if os(Linux)
            @Test func snapshotDistinguishesInvalidBytesFromReplacementCharacters() async throws {
                try await isolated { _, cli in
                    try await cli.sh(
                        #"printf 'abc' > "$(printf '\377')"; ln -s "$(printf '\377')" target"#
                    )
                    let invalid = try await FirstAppFixture.snapshot(cli)
                    #expect(invalid.contains(#""\udcff":"#))
                    #expect(invalid.contains(#"["link","\udcff"]"#))
                    try await cli.sh(#"mv "$(printf '\377')" '�'; rm target && ln -s '�' target"#)
                    let valid = try await FirstAppFixture.snapshot(cli)
                    #expect(valid.contains(#""\ufffd":"#))
                    #expect(valid.contains(#"["link","\ufffd"]"#))
                    #expect(invalid != valid)
                }
            }

            @Test func snapshotDistinguishesLiteralFilenames() async throws {
                try await isolated { _, cli in
                    let composed = "caf\u{e9}"
                    let decomposed = "cafe\u{301}"
                    try await FirstAppWorkspace.change(cli, [.text(composed, "sample")], legacy: "")
                    let first = try await FirstAppFixture.snapshot(cli)
                    try await FirstAppWorkspace.change(
                        cli,
                        [.text(decomposed, "sample")],
                        legacy: ""
                    )
                    let both = try await FirstAppFixture.snapshot(cli)
                    try await FirstAppWorkspace.change(cli, [.remove(composed)], legacy: "")
                    let second = try await FirstAppFixture.snapshot(cli)
                    #expect(first != second)
                    #expect(both != first && both != second)
                }
            }
        #endif

        @Test func nestedBinarySnapshotContainsOnlyMetadata() async throws {
            try await isolated { _, cli in
                var bytes = Data()
                for _ in 0..<1025 { bytes.append(contentsOf: UInt8.min...UInt8.max) }
                try await FirstAppWorkspace.change(
                    cli,
                    [
                        .directory("nested"), .bytes("nested/measurement.bin", bytes),
                        .text("nested/notes", "private-workspace-content"),
                    ],
                    legacy: ""
                )
                let result = try await FirstAppFixture.snapshot(cli)
                #expect(!result.contains("private-workspace-content"))
                let entries = try FirstAppFixture.object(result)
                #expect(
                    Set(entries.keys) == Set(["nested", "nested/measurement.bin", "nested/notes"])
                )
                let entry = try #require(entries["nested/measurement.bin"] as? [Any])
                #expect(
                    entry.last as? [String] == [
                        "file", "85e1298a87a2077b5de87c6ea60e77be9ceba06f955c51b73676ee5a71f1187f",
                    ]
                )
                await #expect(throws: AppTerminalError.self) {
                    try await FirstAppWorkspace.read(cli, path: "nested/measurement.bin")
                }
            }
        }

        @Test func refusesRedirectedWorkspaceAndSplitHost() async throws {
            try await isolated { home, cli in
                let outside = home.appendingPathComponent("other")
                try FileManager.default.createDirectory(
                    at: outside,
                    withIntermediateDirectories: false
                )
                try FileManager.default.createSymbolicLink(
                    at: home.appendingPathComponent("work"),
                    withDestinationURL: outside
                )
                await #expect(throws: AppsFixtureFiles.Failure.self) {
                    try await FirstAppWorkspace.change(
                        cli,
                        [.text("marker", "wrong machine")],
                        legacy: ""
                    )
                }
                #expect(try FileManager.default.contentsOfDirectory(atPath: outside.path).isEmpty)
                let remote = try await WendyE2ESession.begin(
                    for: .init(id: "remote", name: "remote", address: "example.invalid"),
                    workingDirectory: cli.workingDirectory,
                    env: cli.env
                )
                #expect(!FirstAppWorkspace.local(remote))
                await #expect(throws: AppTerminalError.self) {
                    try await FirstAppWorkspace.snapshot(remote)
                }
                try await remote.end()
            }
        }
    }
#endif
