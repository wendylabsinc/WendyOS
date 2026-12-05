import Foundation
import Testing
import WendyE2ETesting

@testable import SwiftE2ETestingCLI
@testable import WendyE2ETests

@Suite(.serialized)
struct `native Go coverage` {
    @Test func `real invocations union statements once and omit generated source and normal hooks`()
        throws
    {
        let f = try GoCoverageFixture()
        let left = try f.native("observations/first/test/coverage/go")
        let right = try f.native("observations/different/second/coverage/go")
        #expect(try f.invoke(left, "left") == 0)
        #expect(try f.invoke(left, "left") == 0)
        #expect(try f.invoke(right, "right") == 0)
        #expect(try GoCoverage.checkCLICounters(left) == 2)
        let malformed = left.appendingPathComponent("covcounters.malformed")
        try Data().write(to: malformed)
        #expect(throws: (any Error).self) { try GoCoverage.validateNative([left]) }
        try FileManager.default.removeItem(at: malformed)
        let a = try GoCoverage.profile(
            [left],
            destination: f.run.appendingPathComponent("a"),
            source: f.source
        )
        let b = try GoCoverage.profile(
            [right],
            destination: f.run.appendingPathComponent("b"),
            source: f.source
        )
        let union = try GoCoverage.profile(
            [left, right],
            destination: f.run.appendingPathComponent("union"),
            source: f.source
        )
        let package = "example.test/coverage/go/internal/sample"
        let pa = (a["packages"] as! [String: [String: Int]])[package]!
        let pb = (b["packages"] as! [String: [String: Int]])[package]!
        let combined = (union["packages"] as! [String: [String: Int]])[package]!
        #expect(combined["covered"]! > pa["covered"]!)
        #expect(combined["covered"]! > pb["covered"]!)
        #expect(combined["statements"] == 3)
        #expect(try f.invoke(left, "fail") == 7)
        #expect(try GoCoverage.checkCLICounters(left) == 3)
        #expect(union["statements"] as? Int == a["statements"] as? Int)
        #expect(
            try !String(
                contentsOf: f.run.appendingPathComponent("union/coverage.out"),
                encoding: .utf8
            ).contains("generated.go")
        )
        for role in ["wendy", "wendy-agent"] {
            let files = try CoverageIO.command(
                ["go", "list", "-f={{.GoFiles}}", "./go/cmd/" + role],
                cwd: f.repo
            )
            #expect(!files.contains("coverage_e2e.go"))
        }
        let normal = f.repo.appendingPathComponent("binary-normal")
        _ = try CoverageIO.command(
            ["go", "build", "-o", normal.path, "./go/cmd/wendy"],
            cwd: f.repo
        )
        let untouched = try f.native("ordinary")
        var env = ProcessInfo.processInfo.environment
        env["GOCOVERDIR"] = untouched.path
        #expect(try CoverageIO.execute([normal.path, "left"], environment: env).status == 0)
        #expect(try CoverageIO.children(untouched).isEmpty)
    }

    @Test
    func
        `actual Agent hook resets intervals and merges shared code across binaries without losing metadata`()
        throws
    {
        let f = try GoCoverageFixture(managed: true)
        let first = try f.native("observations/agent/first/coverage/go")
        let mixed = try f.native("observations/mixed/second/coverage/go")
        let startup = try f.native("coverage/bootstrap")
        let controlRoot = URL(fileURLWithPath: "/tmp/e2ecov-" + UUID().uuidString.prefix(8))
        try FileManager.default.createDirectory(at: controlRoot, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: controlRoot) }
        let socket = controlRoot.appendingPathComponent("a.sock")
        let process = Process()
        let stdin = Pipe()
        let stdout = Pipe()
        process.executableURL = f.agent
        process.standardInput = stdin
        process.standardOutput = stdout
        var env = ProcessInfo.processInfo.environment
        env["WENDY_E2E_COVERAGE_SOCKET"] = socket.path
        env["GOCOVERDIR"] = startup.path
        process.environment = env
        try process.run()
        defer {
            try? stdin.fileHandleForWriting.close()
            if process.isRunning { process.terminate() }
            process.waitUntilExit()
        }
        #expect(try GoCoverageFixture.line(stdout.fileHandleForReading) == "ready")
        #expect(
            (try FileManager.default.attributesOfItem(atPath: socket.path)[.posixPermissions]
                as? NSNumber)?.intValue == 0o600
        )
        let pid = try GoCoverage.agentControl(socket.path, operation: "reset")
        try stdin.fileHandleForWriting.write(contentsOf: Data("left\n".utf8))
        #expect(try GoCoverageFixture.line(stdout.fileHandleForReading) == "1")
        #expect(
            try GoCoverage.agentControl(socket.path, operation: "export", directory: first.path)
                == pid
        )
        #expect(try GoCoverage.agentControl(socket.path, operation: "reset") == pid)
        try stdin.fileHandleForWriting.write(contentsOf: Data("right\n".utf8))
        #expect(try GoCoverageFixture.line(stdout.fileHandleForReading) == "2")
        _ = try GoCoverage.agentControl(socket.path, operation: "export", directory: mixed.path)
        let a = try GoCoverage.profile(
            [first],
            destination: f.run.appendingPathComponent("a"),
            source: f.source
        )
        let b = try GoCoverage.profile(
            [mixed],
            destination: f.run.appendingPathComponent("b"),
            source: f.source
        )
        #expect(try f.invoke(mixed, "left") == 0)
        let union = try GoCoverage.profile(
            [mixed],
            destination: f.run.appendingPathComponent("union"),
            source: f.source
        )
        let package = "example.test/coverage/go/internal/sample"
        #expect((a["packages"] as! [String: [String: Int]])[package]!["covered"] == 2)
        #expect((b["packages"] as! [String: [String: Int]])[package]!["covered"] == 2)
        #expect(
            (union["packages"] as! [String: [String: Int]])[package] == [
                "statements": 3, "covered": 3,
            ]
        )
        let metadata = try CoverageIO.files(mixed, prefix: "covmeta.")
        #expect(metadata.count == 2)
        for path in metadata {
            let bytes = try Data(contentsOf: path)
            try FileManager.default.removeItem(at: path)
            #expect(throws: (any Error).self) {
                try GoCoverage.profile(
                    [mixed],
                    destination: f.run.appendingPathComponent("bad"),
                    source: f.source
                )
            }
            try bytes.write(to: path)
        }
        let hash = String(metadata[0].lastPathComponent.dropFirst(8))
        for path in try CoverageIO.files(mixed, prefix: "covcounters." + hash + ".") {
            try FileManager.default.removeItem(at: path)
        }
        #expect(throws: (any Error).self) {
            try GoCoverage.profile(
                [mixed],
                destination: f.run.appendingPathComponent("bad"),
                source: f.source
            )
        }
    }

    @Test func `zero tests and skipped records retain honest no data through bootstrap archive`()
        throws
    {
        let f = try GoCoverageFixture()
        try f.attempt()
        for records: [[String: Any]] in [
            [],
            [
                [
                    "test": "fixture/test()", "sourceID": try f.source["sourceID"]!,
                    "status": "skipped",
                ]
            ],
        ] {
            try f.records(records)
            #expect(try GoCoverage(repo: f.repo, run: f.run).deriveAttempt() == 0)
            let summary = try CoverageIO.read(f.run.appendingPathComponent("coverage/summary.json"))
            #expect(summary["status"] as? String == "no-data")
        }
        let bootstrap = try f.native("coverage/bootstrap")
        try f.invoke(bootstrap, "left")
        try GoCoverage.pack(run: f.run)
        #expect(throws: (any Error).self) {
            try GoCoverage(repo: f.repo, run: f.run).deriveAttempt()
        }
        _ = try CoverageIO.command([
            "tar", "-xzf", f.run.appendingPathComponent("coverage/go-native.tar.gz").path, "-C",
            f.run.path,
        ])
        #expect(try GoCoverage(repo: f.repo, run: f.run).deriveAttempt() == 0)
    }

    @Test func `missing killed counters source changes and timeouts are incomplete`() throws {
        let f = try GoCoverageFixture()
        try f.attempt()
        let native = try f.native("observations/suite/test/coverage/go")
        try f.invoke(native, "left")
        let process = Process()
        let stdout = Pipe()
        process.executableURL = f.cli
        process.arguments = ["hang"]
        process.standardOutput = stdout
        var env = ProcessInfo.processInfo.environment
        env["GOCOVERDIR"] = native.path
        process.environment = env
        try process.run()
        #expect(try GoCoverageFixture.line(stdout.fileHandleForReading) == "2")
        process.terminate()
        process.waitUntilExit()
        #expect(throws: (any Error).self) { try GoCoverage.checkCLICounters(native) }
        try f.records([f.record("test", directory: "observations/suite/test")])
        // Derivation failure is separate from the captured execution outcome.
        #expect(try GoCoverage(repo: f.repo, run: f.run).deriveAttempt() == 1)
        #expect(
            try CoverageIO.read(f.run.appendingPathComponent("attempt.json"))["exitStatus"] as? Int
                == 0
        )
        let before = try CoverageIO.sourceID(repo: f.repo)
        try f.write("deleted.go", "package fixture\n")
        _ = try f.git(["add", "deleted.go"])
        let present = try CoverageIO.sourceID(repo: f.repo)
        try FileManager.default.removeItem(at: f.repo.appendingPathComponent("deleted.go"))
        #expect(try CoverageIO.sourceID(repo: f.repo) != present)
        #expect(try CoverageIO.sourceID(repo: f.repo) != before)
        try f.records([])
        #expect(try GoCoverage(repo: f.repo, run: f.run).deriveAttempt() == 1)
        _ = try f.git(["rm", "--cached", "-f", "deleted.go"])
        try f.write("run/timeout.json", "{}")
        #expect(try GoCoverage(repo: f.repo, run: f.run).deriveAttempt() == 1)
    }

    @Test func `pack retains exact paths bytes totals and partial failure evidence`() throws {
        let f = try GoCoverageFixture()
        try f.attempt()
        var records: [[String: Any]] = []
        for (i, argument) in ["left", "right"].enumerated() {
            let directory = "observations/suite/test-\(i)"
            let native = try f.native(directory + "/coverage/go")
            try f.invoke(native, argument)
            records.append(try f.record(String(i), directory: directory))
        }
        try f.records(records)
        #expect(try GoCoverage(repo: f.repo, run: f.run).deriveAttempt(perTest: true) == 0)
        let paths = try GoCoverage.nativeFiles(run: f.run)
        let original = try Dictionary(
            uniqueKeysWithValues: paths.map {
                (try CoverageIO.relative($0, to: f.run), try Data(contentsOf: $0))
            }
        )
        let profile = try Data(contentsOf: f.run.appendingPathComponent("coverage/coverage.out"))
        let attempt = try Data(contentsOf: f.run.appendingPathComponent("attempt.json"))
        try GoCoverage.pack(run: f.run)
        #expect(!CoverageIO.exists(f.cli))
        #expect(try Data(contentsOf: f.run.appendingPathComponent("attempt.json")) == attempt)
        #expect(
            try Data(contentsOf: f.run.appendingPathComponent("coverage/coverage.out")) == profile
        )
        #expect(throws: (any Error).self) {
            try GoCoverage(repo: f.repo, run: f.run).deriveAttempt()
        }
        try GoCoverage.pack(run: f.run)
        let archive = f.run.appendingPathComponent("coverage/go-native.tar.gz")
        let listing = try CoverageIO.command(["tar", "-tvzf", archive.path])
        #expect(listing.contains("link to") || listing.contains("hrw"))
        _ = try CoverageIO.command(["tar", "-xzf", archive.path, "-C", f.run.path])
        for (path, bytes) in original {
            #expect(try Data(contentsOf: f.run.appendingPathComponent(path)) == bytes)
        }
        #expect(try GoCoverage(repo: f.repo, run: f.run).deriveAttempt(perTest: true) == 0)
        #expect(
            try Data(contentsOf: f.run.appendingPathComponent("coverage/coverage.out")) == profile
        )
        // Counter-only interrupted interval survives packaging and stays incomplete after recovery.
        let partial = f.repo.appendingPathComponent("run-partial")
        try CoverageIO.write(f.source, to: partial.appendingPathComponent("coverage/source.json"))
        try CoverageIO.write(
            [
                [
                    "test": "partial", "status": "incomplete", "sourceID": f.source["sourceID"]!,
                    "directory": "observations/suite/partial",
                ]
            ],
            to: partial.appendingPathComponent("coverage/tests.json")
        )
        try CoverageIO.write(["exitStatus": 9], to: partial.appendingPathComponent("attempt.json"))
        let missing = partial.appendingPathComponent(
            "observations/suite/partial/coverage/go/covcounters.missing.1.0"
        )
        try FileManager.default.createDirectory(
            at: missing.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        try Data("partial evidence".utf8).write(to: missing)
        try GoCoverage.pack(run: partial)
        _ = try CoverageIO.command([
            "tar", "-xzf", partial.appendingPathComponent("coverage/go-native.tar.gz").path, "-C",
            partial.path,
        ])
        #expect(try GoCoverage(repo: f.repo, run: partial).deriveAttempt() == 1)
        #expect(
            try CoverageIO.read(partial.appendingPathComponent("attempt.json"))["exitStatus"]
                as? Int == 9
        )
    }
}

@Suite
struct `coverage fixture child environments` {
    enum Fixture: CaseIterable {
        case context, firstApp, optimizer, local, firstAppPython, optimizerPython
        #if os(macOS) || os(Linux)
            case nativeContext, firstAppTarget, optimizerTarget
        #endif
    }

    @Test(arguments: Fixture.allCases.filter { $0 != .firstAppPython && $0 != .optimizerPython })
    func `actual four product fixture sanitizers retain coverage only when enabled`(
        fixture: Fixture
    ) async throws {
        try await checkCoverage(fixture)
    }

    @Test(arguments: [Fixture.firstAppPython, .optimizerPython])
    func `session-side Python authoring fallbacks retain coverage only when enabled`(
        fixture: Fixture
    ) async throws {
        try await checkCoverage(fixture)
    }

    private func checkCoverage(_ fixture: Fixture) async throws {
        let f = try GoCoverageFixture()
        let normalBin = try f.native("binary-normal")
        let name = WendyE2EMachineOS.current == .windows ? "wendy.exe" : "wendy"
        _ = try CoverageIO.command(
            ["go", "build", "-o", normalBin.appendingPathComponent(name).path, "./go/cmd/wendy"],
            cwd: f.repo
        )
        let coveredBin = f.cli.deletingLastPathComponent()
        #if os(Windows)
            try FileManager.default.copyItem(at: f.cli, to: coveredBin.appendingPathComponent(name))
        #endif

        for enabled in [false, true] {
            let home = try f.native("sanitizer/\(enabled)")
            let native = try f.native("sanitizer/\(enabled)/coverage/go")
            let work = home.appendingPathComponent("work")
            let bin = enabled ? coveredBin : normalBin
            let pathSeparator = WendyE2EMachineOS.current == .windows ? ";" : ":"
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: work.path,
                env: [
                    "HOME": home.path, "TMPDIR": home.appendingPathComponent("tmp").path,
                    "PATH": bin.path + pathSeparator
                        + (ProcessInfo.processInfo.environment["PATH"] ?? ""),
                    "GOCOVERDIR": enabled ? native.path : "",
                ]
            )
            func checkedStdout(_ result: WendyE2EShellResult) -> String {
                #expect(result.status.exitCode == 0)
                #expect(result.stderr.isEmpty)
                return result.stdout
            }
            let stdout: String
            switch fixture {
            case .context:
                // The context fixture checks exit and stderr internally. Its body returns
                // the observed stdout via the sandbox for Swift to check alongside the others.
                try await LegacyContextCLIAssertions.run(
                    cli,
                    body: "pathlib.Path('child-stdout').write_bytes(f.run('left').stdout.encode())"
                )
                stdout = try await LocalCLIAssertions.read(cli, path: "child-stdout")
            #if os(macOS) || os(Linux)
                case .firstAppTarget, .optimizerTarget:
                    let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                        .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
                    let mode = fixture == .optimizerTarget ? "optimize" : "run"
                    stdout = try await checkedStdout(
                        cli.run(
                            executable: tool.path,
                            arguments: ["_first-app-authoring", mode, "left"],
                            timeoutSeconds: 30
                        )
                    )
                case .nativeContext:
                    let prepared = try await cli.run(executable: "/usr/bin/true", timeoutSeconds: 2)
                    try prepared.requireSuccess()
                    let context = try ContextCLIAssertions.Fixture(cli)
                    defer { context.close() }
                    stdout = try await checkedStdout(context.run("left"))
                    try await context.finish()
            #endif
            case .firstApp: stdout = try await checkedStdout(FirstAppFixture.run(cli, ["left"]))
            case .optimizer:
                stdout = try await checkedStdout(OptimizeFixture.run(cli, ["left"], exit: 0))
            case .firstAppPython:
                stdout = try await checkedStdout(FirstAppFixture.runUsingPython(cli, ["left"]))
            case .optimizerPython:
                stdout = try await checkedStdout(
                    OptimizeFixture.runUsingPython(cli, ["left"], exit: 0)
                )
            case .local:
                stdout = try await checkedStdout(LocalCLIAssertions.run(cli, ["left"], exit: 0))
            }
            try await cli.end()
            // Optimizer prepends "project optimize", exercising the sample's other branch.
            var usesOptimizer = fixture == .optimizer || fixture == .optimizerPython
            #if os(macOS) || os(Linux)
                if fixture == .optimizerTarget { usesOptimizer = true }
            #endif
            #expect(stdout.trimmingCharacters(in: .newlines) == (usesOptimizer ? "2" : "1"))
            #expect(try GoCoverage.checkCLICounters(native) == (enabled ? 1 : 0))
            if enabled {
                let profile = try GoCoverage.profile([native], destination: home, source: f.source)
                let packages = try #require(profile["packages"] as? [String: [String: Int]])
                #expect(
                    try #require(packages["example.test/coverage/go/internal/sample"]?["covered"])
                        > 0
                )
            } else {
                #expect(try FileManager.default.contentsOfDirectory(atPath: native.path).isEmpty)
            }
        }
    }
}
