import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsProjectFixtureTests {
    /** The normal CLI scaffold keeps its identity and unrelated settings when HTTP inputs are copied. */
    @Test
    func `configures a real initialized project without replacing its identity`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            try await AppsProjectFixture.initializePublishProject(cli, directory: "New Project")
            let before = try Self.object(
                AppsProjectFixture.projectData(cli, directory: "New Project")
            )
            let identity = try #require(before["appId"] as? String)
            try #require(!identity.isEmpty)
            try #require(before["platform"] as? String == "linux")
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.write(
                    Data(
                        #"{"env":{"DISPLAY_UNIT":"celsius"},"requiredEnv":["E2E_ATTEMPT"],"entitlements":[{"type":"network","mode":"host"}],"language":"python","unrelated":true}"#
                            .utf8
                    ),
                    to: "wendy.json"
                )
            }
            try AppsProjectFixture.copyHTTPSettings(cli, to: "New Project")
            let after = try Self.object(
                AppsProjectFixture.projectData(cli, directory: "New Project")
            )
            #expect(after["appId"] as? String == identity)
            #expect(after["platform"] as? String == before["platform"] as? String)
            #expect(after["language"] as? String == before["language"] as? String)
            #expect((after["env"] as? [String: String])?["DISPLAY_UNIT"] == "celsius")
            #expect(after["requiredEnv"] as? [String] == ["E2E_ATTEMPT"])
            #expect((after["entitlements"] as? [[String: String]])?.first?["mode"] == "host")
            #expect(after["unrelated"] == nil)

            let attempt = "quoted \"value\"\nUnicode: °"
            try AppsProjectFixture.configurePromotion(cli, attempt: attempt)
            let promotion = try Self.object(AppsProjectFixture.projectData(cli))
            #expect(promotion["language"] as? String == "go")
            #expect((promotion["env"] as? [String: String])?["E2E_ATTEMPT"] == attempt)
            #expect((promotion["env"] as? [String: String])?["DISPLAY_UNIT"] == "celsius")
            #expect(promotion["unrelated"] as? Bool == true)
        }
    }

    /** Compile the actual sample twice; editing B never changes the already-built A executable. */
    @Test
    func `bakes version A and edits version B using the real sample source`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            let sourceDirectory = URL(fileURLWithPath: AppsDeploymentFixture.observerPath)
                .deletingLastPathComponent().deletingLastPathComponent()
                .appendingPathComponent(".github/ci-tests/apps-deployments-small").path
            let source = try AppsFixtureFiles.withDirectory(
                cli,
                path: sourceDirectory
            ) { try $0.read("main.go") }
            try AppsFixtureFiles.withRoot(cli) { try $0.write(source, to: "main.go") }
            try AppsProjectFixture.bakeCachedVersionA(cli)
            let compile = [
                "-u", "GOOS", "-u", "GOARCH", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off",
                "GOTOOLCHAIN=local", "go", "build", "-trimpath", "-buildvcs=false", "-ldflags",
                "-s -w",
            ]
            let a = try await cli.run(
                executable: "/usr/bin/env",
                arguments: compile + ["-o", "sample-A", "main.go"],
                timeoutSeconds: 180
            )
            try a.requireSuccess()
            let aVersion = try await cli.run(
                executable: "./sample-A",
                arguments: ["--version"],
                timeoutSeconds: 180
            )
            try aVersion.requireSuccess()
            #expect(aVersion.stdout == "1.0.0\n")
            let cached = try AppsProjectFixture.recordCompiledServer(
                cli,
                path: "sample-A",
                receipt: "cached-A.sha256"
            )
            try AppsProjectFixture.markDirectRun(cli)
            let checksumTool = cli.machine.os == .macOS ? "/usr/bin/shasum" : "/usr/bin/sha256sum"
            let checksumArguments =
                cli.machine.os == .macOS ? ["-a", "256", "sample-A"] : ["sample-A"]
            let independent = try await cli.run(
                executable: checksumTool,
                arguments: checksumArguments,
                timeoutSeconds: 10
            )
            try independent.requireSuccess()
            let receipt = try AppsFixtureFiles.withRoot(cli) { try $0.read("cached-A.sha256") }
            #expect(String(decoding: receipt, as: UTF8.self) == independent.stdout)
            try AppsProjectFixture.editSourceToVersionB(cli)
            let b = try await cli.run(
                executable: "/usr/bin/env",
                arguments: compile + ["-o", "sample-B", "main.go"],
                timeoutSeconds: 180
            )
            try b.requireSuccess()
            let bVersion = try await cli.run(
                executable: "./sample-B",
                arguments: ["--version"],
                timeoutSeconds: 180
            )
            try bVersion.requireSuccess()
            #expect(bVersion.stdout == "2.0.0\n")
            let edited = try AppsProjectFixture.recordCompiledServer(
                cli,
                path: "sample-B",
                receipt: "edited-B.sha256"
            )
            #expect(cached.digest != edited.digest)
            let retainedReceipt = try AppsFixtureFiles.withRoot(cli) { files in
                let marker = try files.read("direct-owned-app")
                #expect(marker.isEmpty)
                try files.write(Data("retained marker".utf8), to: "direct-owned-app")
                return try files.read("cached-A.sha256")
            }
            try AppsProjectFixture.markDirectRun(cli)
            let marker = try AppsFixtureFiles.withRoot(cli) { try $0.read("direct-owned-app") }
            #expect(String(decoding: marker, as: UTF8.self) == "retained marker")
            #expect(retainedReceipt == receipt)
            let retained = try await cli.run(
                executable: "./sample-A",
                arguments: ["--version"],
                timeoutSeconds: 180
            )
            try retained.requireSuccess()
            #expect(retained.stdout == "1.0.0\n")
            #expect(
                try AppsFixtureFiles.withRoot(cli) { try $0.read("version.txt") }
                    == Data("2.0.0\n".utf8)
            )
            let removed = ["main.go", "version.txt", "sample-A", "sample-B"]
            let cleanup = try await cli.run(
                executable: "/bin/rm",
                arguments: removed,
                timeoutSeconds: 180
            )
            try cleanup.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) { files in
                for path in removed {
                    let exists = try files.regularFileExists(path)
                    #expect(!exists)
                }
                let retainedMarker = try files.read("direct-owned-app")
                let retainedReceipt = try files.read("cached-A.sha256")
                #expect(retainedMarker == Data("retained marker".utf8))
                #expect(retainedReceipt == receipt)
            }
            let retainedSource = try AppsFixtureFiles.withDirectory(
                cli,
                path: sourceDirectory
            ) { try $0.read("main.go") }
            #expect(retainedSource == source)
        }
    }

    /** Malformed configuration and absent source markers fail before altering owned inputs. */
    @Test
    func `refuses invalid JSON missing fields and an unexpected source without changes`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()

            for input in ["not JSON", "[]", #"{"env":null}"#] {
                try AppsFixtureFiles.withRoot(cli) {
                    try $0.write(Data(input.utf8), to: "wendy.json")
                }
                #expect(throws: AppsFixtureFiles.Failure.invalidJSON) {
                    try AppsProjectFixture.configurePromotion(cli, attempt: "test")
                }
                #expect(try AppsProjectFixture.projectData(cli) == Data(input.utf8))
            }
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.write(Data("package main\n".utf8), to: "main.go")
                try files.write(Data("retained\n".utf8), to: "version.txt")
            }
            #expect(throws: AppsFixtureFiles.Failure.invalidSource) {
                try AppsProjectFixture.bakeCachedVersionA(cli)
            }
            try AppsFixtureFiles.withRoot(cli) { files in
                let source = try files.read("main.go")
                let version = try files.read("version.txt")
                #expect(source == Data("package main\n".utf8))
                #expect(version == Data("retained\n".utf8))
            }
        }
    }

    /** Real symlinks/FIFOs and traversal cannot escape or hang a session-local read or write. */
    @Test
    func `rejects symlinks FIFOs traversal and oversized files without touching the control`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            let external = try #require(cli.env["TMPDIR"])
            try AppsFixtureFiles.withDirectory(cli, path: external) {
                try $0.write(Data("control".utf8), to: "control")
            }
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.requireSymbolicLink("link", to: external + "/control")
                try files.requireSymbolicLink("escape", to: external)
            }
            let fifo = try await cli.run(
                executable: "/usr/bin/mkfifo",
                arguments: ["blocked"],
                timeoutSeconds: 180
            )
            try fifo.requireSuccess()
            let start = ContinuousClock.now
            try AppsFixtureFiles.withRoot(cli) { files in
                for path in [
                    "link", "blocked", "escape/control", "../control", external + "/control",
                ] {
                    #expect(throws: AppsFixtureFiles.Failure.self) { try files.read(path) }
                }
                for path in ["link", "blocked", "escape/control", "../control"] {
                    #expect(throws: AppsFixtureFiles.Failure.self) {
                        try files.write(Data("changed".utf8), to: path)
                    }
                    #expect(throws: AppsFixtureFiles.Failure.self) {
                        try files.ensureRegularFile(path)
                    }
                }
                try files.write(Data("abc".utf8), to: "bounded")
                try files.write(Data("retained receipt".utf8), to: "receipt")
                #expect(throws: AppsFixtureFiles.Failure.notRegular) {
                    try AppsProjectFixture.recordCompiledServer(
                        cli,
                        path: "bounded",
                        receipt: "blocked"
                    )
                }
                #expect(throws: AppsFixtureFiles.Failure.notRegular) {
                    try AppsProjectFixture.recordCompiledServer(
                        cli,
                        path: "blocked",
                        receipt: "receipt"
                    )
                }
                let receipt = try files.read("receipt")
                #expect(String(decoding: receipt, as: UTF8.self) == "retained receipt")
                #expect(throws: AppsFixtureFiles.Failure.tooLarge) {
                    try files.read("bounded", limit: 2)
                }
            }
            #expect(start.duration(to: .now) < .seconds(2))
            let control = try AppsFixtureFiles.withDirectory(cli, path: external) {
                try $0.read("control")
            }
            try #require(control == Data("control".utf8))
            let cleanup = try await cli.run(
                executable: "/bin/rm",
                arguments: ["link", "escape", "blocked", "bounded", external + "/control"],
                timeoutSeconds: 180
            )
            try cleanup.requireSuccess()
        }
    }

    /** Refused updates leave the original intact; atomic writers remove their temporary files. */
    @Test
    func `keeps original files on refusal and leaves no atomic write temporary files`() async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()

            try AppsFixtureFiles.withRoot(cli) { files in
                try files.write(Data("var imageVersion string\n".utf8), to: "main.go")
            }
            let fifo = try await cli.run(
                executable: "/usr/bin/mkfifo",
                arguments: ["version.txt"],
                timeoutSeconds: 180
            )
            try fifo.requireSuccess()
            #expect(throws: AppsFixtureFiles.Failure.notRegular) {
                try AppsProjectFixture.bakeCachedVersionA(cli)
            }
            #expect(
                try AppsFixtureFiles.withRoot(cli) { try $0.read("main.go") }
                    == Data("var imageVersion string\n".utf8)
            )
            let removedFIFO = try await cli.run(
                executable: "/bin/rm",
                arguments: ["version.txt"],
                timeoutSeconds: 180
            )
            try removedFIFO.requireSuccess()
            try AppsProjectFixture.bakeCachedVersionA(cli)
            try AppsFixtureFiles.withRoot(cli) { files in
                #expect(throws: AppsFixtureFiles.Failure.tooLarge) {
                    try files.write(Data(repeating: 0, count: 1_048_577), to: "version.txt")
                }
                let version = try files.read("version.txt")
                #expect(version == Data("1.0.0\n".utf8))
            }
            let temporaryFiles = try await cli.run(
                executable: "/usr/bin/find",
                arguments: [".", "-name", ".apps-fixture-*", "-print"],
                timeoutSeconds: 180
            )
            try temporaryFiles.requireSuccess()
            try #require(temporaryFiles.stdout.isEmpty)
            let cleanup = try await cli.run(
                executable: "/bin/rm",
                arguments: ["main.go", "version.txt"],
                timeoutSeconds: 180
            )
            try cleanup.requireSuccess()
        }
    }

    private static func object(_ data: Data) throws -> [String: Any] {
        guard let value = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            throw AppsFixtureFiles.Failure.invalidJSON
        }
        return value
    }
}
