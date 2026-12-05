import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsPublishWorkspaceTests {
    /** Real CLI/Git setup for scripted publication, stopping before any Cloud create/publish. */
    @Test
    func `initializes the inferred project and untagged branch`()
        async throws
    {
        #if os(macOS) || os(Linux)
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("mkdir control && printf retained > control/marker")
                let cwd = try #require(cli.workingDirectory)
                _ = try await AppsSmallLayoutFixture.tool(
                    cli,
                    "git",
                    ["-C", cwd + "/control", "init", "-b", "untouched"]
                )
                try AppsProjectFixture.writeHTTPProject(
                    cli,
                    app: "sh.wendy.e2e.local-scripted",
                    port: 38621
                )
                let beforeRoot = try AppsProjectFixture.projectData(cli)
                let directory = "SH.WENDY.E2E.LOCAL-SCRIPTED"
                try await AppsProjectFixture.initializePublishProject(cli, directory: directory)
                struct Project: Decodable {
                    let appId: String
                    let platform: String
                    let version: String
                    let env: [String: String]?
                }
                let initialized = try JSONDecoder().decode(
                    Project.self,
                    from: AppsProjectFixture.projectData(cli, directory: directory)
                )
                #expect(initialized.appId == "sh.wendy.e2e.local-scripted")
                #expect(initialized.platform == "linux")
                try AppsProjectFixture.copyHTTPSettings(cli, to: directory)
                try await AppsProjectFixture.initializePublishBranch(cli, directory: directory)
                let configured = try JSONDecoder().decode(
                    Project.self,
                    from: AppsProjectFixture.projectData(cli, directory: directory)
                )
                #expect(
                    configured.appId == initialized.appId
                        && configured.platform == initialized.platform
                        && configured.version == initialized.version
                )
                #expect(configured.env?["DISPLAY_UNIT"] == "fahrenheit")
                let branch = try await AppsSmallLayoutFixture.tool(
                    cli,
                    "git",
                    ["-C", cwd + "/" + directory, "symbolic-ref", "--short", "HEAD"]
                )
                #expect(branch == "e2e-first-publish")
                let root = try await AppsSmallLayoutFixture.tool(
                    cli,
                    "git",
                    ["-C", cwd + "/" + directory, "rev-parse", "--show-toplevel"]
                )
                #expect(
                    URL(fileURLWithPath: root).resolvingSymlinksInPath().path
                        == URL(fileURLWithPath: cwd + "/" + directory).resolvingSymlinksInPath()
                        .path
                )
                #expect(try AppsProjectFixture.projectData(cli) == beforeRoot)
                #expect(
                    try await AppsSmallLayoutFixture.tool(
                        cli,
                        "git",
                        ["-C", cwd + "/control", "symbolic-ref", "--short", "HEAD"]
                    ) == "untouched"
                )
                let marker = try AppsFixtureFiles.withRoot(cli) { try $0.read("control/marker") }
                #expect(String(decoding: marker, as: UTF8.self) == "retained")
            }
        #endif
    }

    /** Fresh mkdir refusal happens before init; unsafe paths cannot select another workspace. */
    @Test
    func `refuses existing and unsafe project directories`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await cli.sh(
                "mkdir existing control && printf retained > existing/marker && printf control > control/marker && ln -s control linked && mkfifo blocked"
            )
            for path in ["existing", "linked", "blocked"] {
                await #expect(throws: AppsFixtureFiles.Failure.alreadyExists) {
                    try await AppsProjectFixture.initializePublishProject(cli, directory: path)
                }
            }
            await #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                try await AppsProjectFixture.initializePublishProject(cli, directory: "../escape")
            }
            let existing = try AppsFixtureFiles.withRoot(cli) { try $0.read("existing/marker") }
            let control = try AppsFixtureFiles.withRoot(cli) { try $0.read("control/marker") }
            #expect(String(decoding: existing, as: UTF8.self) == "retained")
            #expect(String(decoding: control, as: UTF8.self) == "control")
            #expect(
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.regularFileExists("existing/wendy.json")
                } == false
            )
        }
    }

    /** A real Git refusal remains a command failure; the initialized project survives for diagnosis. */
    @Test
    func `retains real Git diagnostics and the project when repository setup refuses`() async throws
    {
        #if os(macOS) || os(Linux)
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("true")
                let directory = "Project With Spaces"
                try await AppsProjectFixture.initializePublishProject(cli, directory: directory)
                let before = try AppsProjectFixture.projectData(cli, directory: directory)
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.overwrite(Data("invalid git metadata".utf8), to: directory + "/.git")
                }
                do {
                    try await AppsProjectFixture.initializePublishBranch(cli, directory: directory)
                    Issue.record("Git unexpectedly accepted invalid repository metadata")
                } catch let error as AppsSmallLayoutFixture.CommandFailure {
                    #expect(error.code != 0)
                    #expect(error.command.contains("git"))
                    #expect(
                        error.stderr.lowercased().contains("fatal") && error.stderr.contains(".git")
                    )
                }
                #expect(try AppsProjectFixture.projectData(cli, directory: directory) == before)
            }
        #endif
    }
}
