#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite struct ProjectAuthoringControlTests {
        /// This control owns its own HOME and never points a session at the ambient config.
        private func isolated(_ body: (URL, WendyE2ESession) async throws -> Void) async throws {
            let home = FileManager.default.temporaryDirectory.appendingPathComponent(
                "authoring-control-" + UUID().uuidString
            )
            let work = home.appendingPathComponent("work")
            try FileManager.default.createDirectory(
                at: home,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer {
                do { try FileManager.default.removeItem(at: home) } catch { Issue.record(error) }
            }
            try FileManager.default.createDirectory(at: work, withIntermediateDirectories: false)
            var environment = ["HOME": home.path]
            if let binaryDirectory = WendyE2EEnvironment.cliBinDirectory {
                environment["PATH"] = binaryDirectory + ":$PATH"
            }
            let cli = try await WendyE2ESession.begin(
                for: .cli,
                workingDirectory: work.path,
                env: environment
            )
            do { try await body(home, cli) } catch {
                try await cli.end()
                throw error
            }
            try await cli.end()
        }

        @Test func `authoring rejects a redirected work directory before staging any project`()
            async throws
        {
            try await isolated { home, cli in
                let outside = FileManager.default.temporaryDirectory.appendingPathComponent(
                    "outside-authoring-" + UUID().uuidString
                )
                try FileManager.default.createDirectory(
                    at: outside,
                    withIntermediateDirectories: false
                )
                defer {
                    do { try FileManager.default.removeItem(at: outside) } catch {
                        Issue.record(error)
                    }
                }
                let work = home.appendingPathComponent("work")
                try FileManager.default.removeItem(at: work)
                try FileManager.default.createSymbolicLink(at: work, withDestinationURL: outside)
                let directory = AuthoringDirectory()
                await #expect(throws: AppTerminalError.self) {
                    try await directory.prepare(cli, kind: "services")
                }
                #expect(try FileManager.default.contentsOfDirectory(atPath: outside.path).isEmpty)
                try await directory.remove()
            }
        }

        @Test
        func
            `attach requires valid UTF8 on each stream and accepts a literal replacement character`()
            async throws
        {
            try await isolated { _, cli in
                for (command, stream, code) in [
                    (#"printf '\377'"#, "stdout", 0), (#"printf '\377' >&2"#, "stderr", 0),
                    (#"printf '\377' >&2; exit 7"#, "stderr", 7),
                ] {
                    do {
                        _ = try await cli.run(
                            executable: "/bin/sh",
                            arguments: ["-c", command],
                            timeoutSeconds: 2,
                            requireUTF8: true
                        )
                        Issue.record("Expected invalid UTF-8 in \(stream)")
                    } catch WendyOwnedProcessError.invalidUTF8(
                        let actual,
                        let exit,
                        let signal,
                        let timedOut
                    ) {
                        #expect(actual == stream && exit == code && signal == 0 && !timedOut)
                    }
                }
                let result = try await cli.run(
                    executable: "/bin/sh",
                    arguments: ["-c", "printf '�'; printf '�' >&2; exit 7"],
                    timeoutSeconds: 2,
                    requireUTF8: true
                )
                #expect(result.stdout == "�" && result.stderr == "�")
                #expect(result.status.exitCode == 7 && !result.timedOut)
            }
        }

        @Test
        func `attach EOF rejects a successful leader that leaves a descendant and still reaps it`()
            async throws
        {
            try await isolated { home, cli in
                for leak in [false, true] {
                    let childFile = home.appendingPathComponent("descendant")
                    let shell = #"""
                        set -eu
                        original=$(stty -g)
                        trap '' HUP
                        if [ "$1" = leak ]; then sleep 30 </dev/null >/dev/null 2>&1 & echo "$!" > "$2"; fi
                        stty -icanon -echo min 1 time 0
                        printf 'READY\n'
                        dd bs=1 count=1 of=/dev/null 2>/dev/null
                        stty "$original"
                        printf '\nCLOSED control\n'
                        """#
                    try await cli.withProcess(
                        executable: "/bin/sh",
                        arguments: [
                            "-c", shell, "attach-control", leak ? "leak" : "clean", childFile.path,
                        ],
                        mode: .pty(rows: 22, columns: 360),
                        timeoutSeconds: 6
                    ) { process in
                        var bytes: [UInt8] = []
                        let deadline = ContinuousClock.now.advanced(by: .seconds(3))
                        while !String(decoding: bytes, as: UTF8.self).contains("READY") {
                            guard let chunk = try await process.readStdout(deadline: deadline)
                            else { throw AppTerminalError("Missing control shell") }
                            bytes += chunk
                        }
                        let original = try #require(await process.initialTerminalAttributes)
                        do {
                            try await AppAttachTerminal.finishShell(
                                process,
                                app: "control",
                                original: original
                            )
                            #expect(!leak, "Clean foreground exit accepted a surviving descendant")
                        } catch WendyE2ELiveProcessError.descendantCleanupRequired {
                            try #require(leak)
                        }
                    }
                    if leak {
                        let text = try String(contentsOf: childFile, encoding: .utf8)
                            .trimmingCharacters(in: .whitespacesAndNewlines)
                        let pid = try #require(Int32(text))
                        try #require(pid > 1)
                        #expect(kill(pid, 0) == -1 && errno == ESRCH)
                    }
                }
            }
        }

        @Test func `remote size waits for the newline after a split dimension`() async throws {
            try await isolated { _, cli in
                for (tail, expected) in [(" 360", "22 360"), ("0", "22 3600")] {
                    let prefix = tail == "0" ? "22 360" : "22"
                    try await cli.withProcess(
                        executable: "/bin/sh",
                        arguments: [
                            "-c",
                            #"printf 'stale 22 360\nprobe %s' "$1"; sleep 0.12; printf '%s\n' "$2""#,
                            "size", prefix, tail,
                        ],
                        mode: .pty(rows: 22, columns: 360)
                    ) { child in
                        var screen = try WendyE2ETerminalScreen(rows: 22, columns: 360)
                        let row = try await AppAttachTerminal.readSize(
                            child,
                            screen: &screen,
                            tag: "probe",
                            deadline: .now.advanced(by: .seconds(2))
                        )
                        #expect(row == "probe " + expected)
                        try #require(
                            try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess
                        )
                    }
                }
            }
        }

        @Test func `remote size rejects stale rows and incomplete zero exit`() async throws {
            try await isolated { _, cli in
                try await cli.withProcess(
                    executable: "/bin/sh",
                    arguments: ["-c", #"printf 'older 37 117\nprobe 22 360'"#],
                    mode: .pty(rows: 22, columns: 360)
                ) { child in
                    var screen = try WendyE2ETerminalScreen(rows: 22, columns: 360)
                    _ = try screen.feed(Array("probe 22 360\r\n".utf8))
                    do {
                        _ = try await AppAttachTerminal.readSize(
                            child,
                            screen: &screen,
                            tag: "probe",
                            deadline: .now.advanced(by: .seconds(2))
                        )
                        Issue.record("Accepted a previous row or an unterminated probe")
                    } catch is AppTerminalError {}
                    try #require(
                        try await child.wait(deadline: .now.advanced(by: .seconds(2))).isSuccess
                    )
                }
            }
        }

        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_CLI_BIN_DIR"] != nil
                    && ProjectAuthoringFixture.supported
            )
        )
        func `fresh project commands preserve existing non JSON config after interactive success`()
            async throws
        {
            try await isolated { home, cli in
                let original = home.appendingPathComponent(".wendy")
                try AuthoringDirectory.createConfig(original)
                let file = original.appendingPathComponent("config.json")
                let bytes = Data("private existing config which is not JSON".utf8)
                try bytes.write(to: file)
                let directory = AuthoringDirectory()
                try await directory.prepare(cli, kind: "services")
                let root = try await directory.state().root
                let before = try await ProjectAuthoringFixture.observe(cli, root: root)
                let manifest = try #require(before["manifest"] as? [String: Any])
                _ = try await ProjectAuthoringFixture.terminal(
                    cli,
                    root: root,
                    name: "discard",
                    configDirectory: AuthoringDirectory.config(in: root),
                    arguments: ["project"],
                    steps: [
                        .init("Edit project (app defaults)", send: "Discard changes and exit\r")
                    ]
                )
                try await ProjectAuthoringFixture.inspectInFreshProcesses(
                    cli,
                    root: root,
                    expected: manifest
                )
                try await directory.remove()
                #expect(try Data(contentsOf: file) == bytes)
                #expect(
                    try FileManager.default.attributesOfItem(atPath: file.path)[.posixPermissions]
                        as? Int == 0o600
                )
            }
        }

        @Test func `authoring uses a private config and preserves prior bytes and permissions`()
            async throws
        {
            try await isolated { home, cli in
                let config = home.appendingPathComponent(".wendy")
                try AuthoringDirectory.createConfig(config)
                let file = config.appendingPathComponent("config.json")
                let bytes = Data("private existing bytes".utf8)
                try bytes.write(to: file)
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o640],
                    ofItemAtPath: file.path
                )
                let directory = AuthoringDirectory()
                try await directory.prepare(cli, kind: "init")
                let root = try await directory.state().root
                let transcript = try await ProjectAuthoringFixture.terminal(
                    cli,
                    root: root,
                    name: "private-config",
                    configDirectory: AuthoringDirectory.config(in: root),
                    launcher: [
                        "/bin/sh", "-c",
                        #"test "$WENDY_CONFIG_DIR" != "$HOME/.wendy" && cat "$WENDY_CONFIG_DIR/config.json""#,
                    ],
                    arguments: [],
                    steps: [.init("completionPromptDismissed")]
                )
                #expect(!transcript.contains("private existing bytes"))
                #expect(
                    try Set(FileManager.default.contentsOfDirectory(atPath: root)) == [
                        "project", "authoring-config",
                    ]
                )
                let retained = AuthoringDirectory.config(in: root)
                for (path, mode) in [
                    (retained.path, 0o700), (retained.path + "/config.json", 0o600),
                ] {
                    #expect(
                        try FileManager.default.attributesOfItem(atPath: path)[.posixPermissions]
                            as? Int == mode
                    )
                }
                try await directory.remove()
                #expect(try Data(contentsOf: file) == bytes)
                #expect(
                    try FileManager.default.attributesOfItem(atPath: file.path)[.posixPermissions]
                        as? Int == 0o640
                )
            }
        }

        @Test func `authoring refuses redirected or shared config before creating projects`()
            async throws
        {
            for kind in ["symlink-directory", "symlink-file", "hardlink", "writable", "fifo"] {
                try await isolated { home, cli in
                    let outside = home.appendingPathComponent("protected")
                    let config = home.appendingPathComponent(".wendy")
                    let file = config.appendingPathComponent("config.json")
                    let bytes = Data("private".utf8)
                    try bytes.write(to: outside)
                    let fm = FileManager.default
                    if kind == "symlink-directory" {
                        try fm.createSymbolicLink(at: config, withDestinationURL: home)
                    } else {
                        try fm.createDirectory(at: config, withIntermediateDirectories: false)
                        switch kind {
                        case "symlink-file":
                            try fm.createSymbolicLink(at: file, withDestinationURL: outside)
                        case "hardlink": try fm.linkItem(at: outside, to: file)
                        case "fifo": try #require(mkfifo(file.path, 0o600) == 0)
                        default:
                            try fm.setAttributes(
                                [.posixPermissions: 0o770],
                                ofItemAtPath: config.path
                            )
                        }
                    }
                    let directory = AuthoringDirectory()
                    await #expect(throws: AppTerminalError.self) {
                        try await directory.prepare(cli, kind: "init")
                    }
                    #expect(
                        try fm.contentsOfDirectory(atPath: home.appendingPathComponent("work").path)
                            .isEmpty
                    )
                    #expect(try Data(contentsOf: outside) == bytes)
                }
            }
        }

        @Test func `authoring rejects linked and special manifests before reading contents`() throws
        {
            let fm = FileManager.default
            let root = fm.temporaryDirectory.appendingPathComponent(
                "manifest-control-" + UUID().uuidString
            )
            try fm.createDirectory(at: root, withIntermediateDirectories: false)
            defer { do { try fm.removeItem(at: root) } catch { Issue.record(error) } }
            let privateFile = root.appendingPathComponent("private")
            try Data("private".utf8).write(to: privateFile)
            let project = root.appendingPathComponent("project")
            try fm.createDirectory(at: project, withIntermediateDirectories: false)
            let file = project.appendingPathComponent("wendy.json")
            for kind in ["symlink", "hardlink", "fifo"] {
                switch kind {
                case "symlink": try fm.createSymbolicLink(at: file, withDestinationURL: privateFile)
                case "hardlink": try fm.linkItem(at: privateFile, to: file)
                default: try #require(mkfifo(file.path, 0o600) == 0)
                }
                #expect(throws: AppTerminalError.self) {
                    _ = try AuthoringDirectory.observe(project)
                }
                try fm.removeItem(at: file)
            }
        }

        @Test func `authoring requires fresh prompts and successful exit`() async throws {
            try await isolated { home, cli in
                for (source, steps) in [
                    ("printf ready; exit 7", [ProjectAuthoringFixture.Step("ready")]),
                    ("printf ready", [.init("missing")]),
                    (
                        "printf ready; read -r answer; exit 0",
                        [.init("ready", send: "y\r"), .init("ready")]
                    ),
                ] {
                    await #expect(throws: AppTerminalError.self) {
                        _ = try await ProjectAuthoringFixture.terminal(
                            cli,
                            root: home.path,
                            name: "negative",
                            workingDirectory: home.path,
                            launcher: ["/bin/sh", "-c", source],
                            arguments: [],
                            steps: steps
                        )
                    }
                }
            }
        }
    }
#endif
