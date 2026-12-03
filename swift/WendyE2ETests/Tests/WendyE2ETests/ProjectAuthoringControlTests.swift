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
            let cli = try await WendyE2ESession.begin(
                for: .cli,
                workingDirectory: work.path,
                env: ["HOME": home.path]
            )
            do { try await body(home, cli) } catch {
                try await cli.end()
                throw error
            }
            try await cli.end()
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
                    launcher: [
                        "/bin/sh", "-c",
                        #"test "$WENDY_CONFIG_DIR" != "$HOME/.wendy" && cat "$WENDY_CONFIG_DIR/config.json""#,
                    ],
                    arguments: [],
                    steps: [.init("completionPromptDismissed")]
                )
                #expect(!transcript.contains("private existing bytes"))
                #expect(try FileManager.default.contentsOfDirectory(atPath: root) == ["project"])
                let retained = home.appendingPathComponent("config-control")
                try AuthoringDirectory.createConfig(retained)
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
