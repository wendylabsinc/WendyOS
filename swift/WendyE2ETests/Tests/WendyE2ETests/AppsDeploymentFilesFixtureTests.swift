import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsDeploymentFilesFixtureTests {
    /** The actual sample serves version and configuration taken from the generated project, without Cloud/device claims. */
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_FILE_CONTROL_PORT"] != nil,
            "Requires an exclusively reserved local HTTP port"
        )
    )
    func `writes HTTP projects consumed by the real local sample`() async throws {
        #if os(macOS) || os(Linux)
            let port = try #require(
                Int(ProcessInfo.processInfo.environment["WENDY_E2E_APPS_FILE_CONTROL_PORT"] ?? "")
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
                try ready.requireSuccess()
                try AppsBuilderFixture.copySmallSource(cli)
                let cwd = try #require(cli.workingDirectory)
                for (version, unit) in [("1.0.0", "fahrenheit"), ("2.0.0", "kelvin")] {
                    try AppsProjectFixture.writeHTTPProject(
                        cli,
                        app: "sh.wendy.e2e.local-files",
                        version: version,
                        port: port
                    )
                    struct Project: Decodable {
                        struct Entitlement: Decodable {
                            let type: String
                            let mode: String?
                            let port: Int?
                        }
                        let appId: String
                        let version: String
                        let language: String
                        let env: [String: String]
                        let requiredEnv: [String]
                        let entitlements: [Entitlement]
                    }
                    let project = try JSONDecoder().decode(
                        Project.self,
                        from: AppsProjectFixture.projectData(cli)
                    )
                    #expect(
                        project.appId == "sh.wendy.e2e.local-files" && project.version == version
                            && project.language == "python"
                    )
                    #expect(project.requiredEnv == ["E2E_ATTEMPT"])
                    #expect(
                        project.entitlements.first?.type == "network"
                            && project.entitlements.first?.mode == "host"
                    )
                    #expect(
                        project.entitlements.last?.type == "http"
                            && project.entitlements.last?.port == port
                    )
                    let compiled = try await cli.run(
                        executable: "/usr/bin/env",
                        arguments: [
                            "-u", "GOOS", "-u", "GOARCH",
                            "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local",
                            "go", "build", "-trimpath",
                            "-buildvcs=false", "-ldflags", "-s -w -X main.imageVersion=" + version,
                            "-o", "local-server", "main.go",
                        ],
                        timeoutSeconds: 180
                    )
                    try compiled.requireSuccess()
                    var environment = project.env
                    let attempt = UUID().uuidString
                    environment["E2E_ATTEMPT"] = attempt
                    let arguments =
                        environment.sorted(by: { $0.key < $1.key }).map { "\($0.key)=\($0.value)" }
                        + [cwd + "/local-server"]
                    let pid = try await cli.withProcess(
                        executable: "/usr/bin/env",
                        arguments: arguments,
                        timeoutSeconds: 30,
                        transcriptLimit: 1_048_576
                    ) { process in
                        try await process.closeStdin()
                        let actual = try await AppsSmallLayoutFixture.response(
                            cli,
                            port: port,
                            expected:
                                .init(
                                    app: "sh.wendy.e2e.local-files",
                                    attempt: attempt,
                                    version: version,
                                    unit: unit,
                                    fileOnly: "default"
                                )
                        )
                        #expect(actual.version == version && actual.unit == unit)
                        return await process.pid
                    }
                    let stopped = try await cli.run(
                        executable: "/bin/kill",
                        arguments: ["-0", String(pid)],
                        timeoutSeconds: 5
                    )
                    #expect(stopped.status.exitCode != 0)
                }
            }
        #endif
    }

    /** Real append/redirection outcomes and permission failures retain diagnostic file contents across a local retry. */
    @Test
    func `keeps ledger bytes through append creation failure retry and concurrent appends`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            let header = "app=sh.wendy.e2e.files\nlabel=° quoted \"name\"\n"
            try AppsDeploymentFilesFixture.writeLedger(cli, text: header)
            try AppsDeploymentFilesFixture.appendLedger(
                cli,
                line: "release=local tag=1.0.0 digest=local-observation"
            )
            let expected = try await cli.run(
                executable: "/usr/bin/printf",
                arguments: ["%s%s\n", header, "release=local tag=1.0.0 digest=local-observation"],
                timeoutSeconds: 5
            )
            try expected.requireSuccess()
            let before = try AppsFixtureFiles.withRoot(cli) { try $0.read("owned-resources.txt") }
            #expect(String(decoding: before, as: UTF8.self) == expected.stdout)
            let path = try #require(cli.workingDirectory) + "/owned-resources.txt"
            try FileManager.default.setAttributes([.posixPermissions: 0o400], ofItemAtPath: path)
            #expect(throws: AppsFixtureFiles.Failure.self) {
                try AppsDeploymentFilesFixture.appendLedger(cli, line: "must not appear")
            }
            #expect(throws: AppsFixtureFiles.Failure.self) {
                try AppsDeploymentFilesFixture.writeLedger(cli, text: "must not replace")
            }
            let old = try await cli.run(
                executable: "/bin/sh",
                arguments: ["-c", "printf 'must not appear\\n' >> owned-resources.txt"],
                timeoutSeconds: 5
            )
            #expect(old.status.exitCode != 0)
            #expect(
                try AppsFixtureFiles.withRoot(cli) { try $0.read("owned-resources.txt") } == before
            )
            try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: path)
            try AppsDeploymentFilesFixture.appendLedger(cli, line: "local file retry recorded")
            try await withThrowingTaskGroup(of: Void.self) { group in
                for index in 0..<8 {
                    group.addTask {
                        try AppsDeploymentFilesFixture.appendLedger(
                            cli,
                            line: "concurrent=\(index)"
                        )
                    }
                }
                try await group.waitForAll()
            }
            let after = try AppsFixtureFiles.withRoot(cli) { try $0.read("owned-resources.txt") }
            let text = String(decoding: after, as: UTF8.self)
            #expect(
                text.hasPrefix(
                    String(decoding: before, as: UTF8.self) + "local file retry recorded\n"
                )
            )
            #expect(text.split(separator: "\n").filter { $0.hasPrefix("concurrent=") }.count == 8)
            #expect(
                Set(text.split(separator: "\n").filter { $0.hasPrefix("concurrent=") })
                    == Set((0..<8).map { Substring("concurrent=\($0)") })
            )
            let removed = try await cli.run(
                executable: "/bin/rm",
                arguments: ["owned-resources.txt"],
                timeoutSeconds: 5
            )
            try removed.requireSuccess()
            try AppsDeploymentFilesFixture.appendLedger(cli, line: "created on append")
            #expect(
                try AppsFixtureFiles.withRoot(cli) { try $0.read("owned-resources.txt") }
                    == Data("created on append\n".utf8)
            )
        }
    }

    /** The cache is a best-effort hint: compare actual old cat/decode results for absent, malformed and valid files. */
    @Test
    func `retains optional receipt semantics without replacing fresh runtime assertions`()
        async throws
    {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            let path = AppsDeploymentFilesFixture.receiptPath(
                app: "local-app",
                asset: "local-asset"
            )
            #expect(
                try AppsDeploymentFilesFixture.appliedReceipt(
                    cli,
                    app: "local-app",
                    asset: "local-asset"
                ) == nil
            )
            let cases = [
                Data(), Data("bad JSON".utf8), Data(#"{"revision":"wrong","entry":1}"#.utf8),
                Data(#"{"revision":1,"entry":"entry-a"}"#.utf8),
                Data(#"{"revision":0,"entry":"","extra":true}"#.utf8),
                Data(#"{"revision":2,"entry":""#.utf8) + Data([255]) + Data(#""}"#.utf8),
            ]
            for input in cases {
                try AppsFixtureFiles.withRoot(cli) { try $0.overwrite(input, to: path) }
                let legacy = try await cli.sh("cat \(path) 2>/dev/null || true") { $0.stdout }
                let old = try? JSONDecoder().decode(
                    AppsDeploymentFixture.AppliedReceipt.self,
                    from: Data(legacy.utf8)
                )
                let current = try AppsDeploymentFilesFixture.appliedReceipt(
                    cli,
                    app: "local-app",
                    asset: "local-asset"
                )
                #expect(current?.revision == old?.revision)
                #expect(current?.entry == old?.entry)
            }
            let absolute = try #require(cli.workingDirectory) + "/" + path
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o200],
                ofItemAtPath: absolute
            )
            let legacyUnreadable = try await cli.sh("cat \(path) 2>/dev/null || true") { $0.stdout }
            #expect(legacyUnreadable.isEmpty)
            #expect(
                try AppsDeploymentFilesFixture.appliedReceipt(
                    cli,
                    app: "local-app",
                    asset: "local-asset"
                ) == nil
            )
            try AppsDeploymentFilesFixture.recordApplied(
                cli,
                app: "local-app",
                asset: "local-asset",
                receipt: .init(revision: 3, entry: "entry-b")
            )
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o600],
                ofItemAtPath: absolute
            )
            let recorded = try AppsDeploymentFilesFixture.appliedReceipt(
                cli,
                app: "local-app",
                asset: "local-asset"
            )
            #expect(recorded?.revision == 3 && recorded?.entry == "entry-b")
        }
    }

    /** Metadata-only predicates preserve test -f; content operations reject links/FIFOs and retain unrelated bytes. */
    @Test
    func `matches marker predicates while refusing unsafe evidence streams`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            for fixture in [
                "missing", "empty", "directory", "FIFO", "regular link", "dangling link",
            ] {
                let cleared = try await cli.run(
                    executable: "/bin/rm",
                    arguments: ["-rf", "direct-owned-app", "control"],
                    timeoutSeconds: 180
                )
                try cleared.requireSuccess()
                try AppsFixtureFiles.withRoot(cli) { files in
                    switch fixture {
                    case "missing", "FIFO", "dangling link": break
                    case "empty": try files.ensureRegularFile("direct-owned-app")
                    case "directory":
                        try files.makeDirectory("direct-owned-app", allowExisting: false)
                    case "regular link": try files.write(Data("control".utf8), to: "control")
                    default: throw AppsFixtureFiles.Failure.invalidSource
                    }
                }
                if fixture == "FIFO" {
                    let fifo = try await cli.run(
                        executable: "/usr/bin/mkfifo",
                        arguments: ["direct-owned-app"],
                        timeoutSeconds: 180
                    )
                    try fifo.requireSuccess()
                }
                if fixture == "regular link" || fixture == "dangling link" {
                    let link = try await cli.run(
                        executable: "/bin/ln",
                        arguments: [
                            "-s", fixture == "regular link" ? "control" : "missing",
                            "direct-owned-app",
                        ],
                        timeoutSeconds: 180
                    )
                    try link.requireSuccess()
                }
                // The independent POSIX oracle remains a real shell predicate.
                let old = try await cli.run(
                    executable: "/bin/sh",
                    arguments: ["-c", "test -f detached-owned-app || test -f direct-owned-app"],
                    timeoutSeconds: 5
                )
                try #require(!old.timedOut)
                try #require(old.status.exitCode == 0 || old.status.exitCode == 1)
                #expect(
                    try AppsDeploymentFilesFixture.hasDetachedMarker(cli) == old.status.isSuccess
                )
            }
            let removedLink = try await cli.run(
                executable: "/bin/rm",
                arguments: ["direct-owned-app"],
                timeoutSeconds: 180
            )
            try removedLink.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.write(Data("retained".utf8), to: "control")
                try files.makeDirectory("directory", allowExisting: false)
            }
            let linked = try await cli.run(
                executable: "/bin/ln",
                arguments: ["-s", "control", "owned-resources.txt"],
                timeoutSeconds: 180
            )
            try linked.requireSuccess()
            let fifo = try await cli.run(
                executable: "/usr/bin/mkfifo",
                arguments: ["blocked"],
                timeoutSeconds: 180
            )
            try fifo.requireSuccess()
            let start = ContinuousClock.now
            #expect(throws: AppsFixtureFiles.Failure.self) {
                try AppsDeploymentFilesFixture.writeLedger(cli, text: "changed")
            }
            #expect(throws: AppsFixtureFiles.Failure.self) {
                try AppsDeploymentFilesFixture.appendLedger(cli, line: "changed")
            }
            try AppsFixtureFiles.withRoot(cli) { files in
                #expect(throws: AppsFixtureFiles.Failure.self) {
                    try files.readIfPresent("owned-resources.txt")
                }
                #expect(throws: AppsFixtureFiles.Failure.self) {
                    try files.readIfPresent("blocked")
                }
                #expect(throws: AppsFixtureFiles.Failure.self) {
                    try files.overwrite(Data("changed".utf8), to: "blocked")
                }
                #expect(throws: AppsFixtureFiles.Failure.self) {
                    try files.append(Data("changed".utf8), to: "directory")
                }
                #expect(throws: AppsFixtureFiles.Failure.self) {
                    try files.readIfPresent("../control")
                }
                let control = try files.read("control")
                #expect(control == Data("retained".utf8))
            }
            #expect(start.duration(to: .now) < .seconds(2))
        }
    }
}
