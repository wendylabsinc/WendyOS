import ArgumentParser
import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct CLIOnlyCoverageTests {
    @Test func `both input orders use the measured Agent denominator and only passing intervals`()
        throws
    {
        let f = try GoCoverageFixture(build: false)
        try f.write(
            "swift/WendyE2ETests/Tests/WendyE2ETests/SuiteTests.swift",
            "@Suite struct suite {\n@Test func pass() {}\n@Test func cancel() {}\n@Test func missing() {}\n@Test func known() {}\n}"
        )
        try f.commit()
        try f.buildBinaries(managed: true)
        let collector = GoCoverage(repo: f.repo, run: f.run)
        let full = f.repo.appendingPathComponent("run-input/swift.123.managed.0001")
        let cli = f.repo.appendingPathComponent("run-input/swift.123.chat.0001")
        try FileManager.default.createDirectory(
            at: full.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        let directory = "observations/suite/pass"
        let native = try f.native(directory + "/coverage/go")
        let control = URL(fileURLWithPath: "/tmp/subset-" + UUID().uuidString)
        let socket = control.appendingPathComponent("a")
        try FileManager.default.createDirectory(at: control, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: control) }
        let agent = Process()
        let input = Pipe()
        let output = Pipe()
        agent.executableURL = f.agent
        agent.standardInput = input
        agent.standardOutput = output
        var env = ProcessInfo.processInfo.environment
        env["WENDY_E2E_COVERAGE_SOCKET"] = socket.path
        env["GOCOVERDIR"] = try f.native("coverage/bootstrap").path
        agent.environment = env
        try agent.run()
        defer {
            try? input.fileHandleForWriting.close()
            if agent.isRunning { agent.terminate() }
            agent.waitUntilExit()
        }
        try #require(try GoCoverageFixture.line(output.fileHandleForReading) == "ready")
        try collector.startCapture(control: socket.path)
        let pid = try GoCoverage.agentControl(socket.path, operation: "reset")
        try #require(try f.invoke(native, "left") == 0)
        try #require(
            try GoCoverage.agentControl(socket.path, operation: "export", directory: native.path)
                == pid
        )
        var row = try f.record("suite/pass()", directory: directory)
        row["testExitStatus"] = 0
        row["agentPID"] = pid
        row["agentExported"] = true
        try f.records([row])
        try f.attempt()
        try f.write(
            "run/test-results.xml",
            #"<testsuite><testcase classname="suite" name="pass()"/></testsuite>"#
        )
        try #require(try collector.finishCapture(control: socket.path) == 0)
        try input.fileHandleForWriting.close()
        agent.waitUntilExit()
        try #require(agent.terminationStatus == 0)
        try FileManager.default.moveItem(at: f.run, to: full)

        let peer = try GoCoverageFixture(cloning: f)
        let cliCollector = GoCoverage(repo: peer.repo, run: peer.run)
        try peer.buildBinaries()
        try cliCollector.startCapture(control: nil)
        let right = try peer.native(directory + "/coverage/go")
        try #require(try peer.invoke(right, "right") == 0)
        var pass = try peer.record("suite/pass()", directory: directory)
        pass["testExitStatus"] = 0
        try peer.records([pass])
        try peer.attempt()
        try peer.write(
            "run/test-results.xml",
            #"<testsuite><testcase classname="suite" name="pass()"/></testsuite>"#
        )
        try #require(try cliCollector.finishCapture(control: nil) == 0)
        let green = peer.repo.appendingPathComponent("run-green-input").appendingPathComponent(
            cli.lastPathComponent
        )
        try FileManager.default.createDirectory(
            at: green.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        try FileManager.default.copyItem(at: peer.run, to: green)
        let failed = "observations/suite/cancel"
        let cancelled = try peer.native(failed + "/coverage/go")
        try #require(try peer.invoke(cancelled, "fail") == 7)
        var red = try peer.record("suite/cancel()", directory: failed)
        red["testExitStatus"] = 1
        red["status"] = "incomplete"
        red["error"] = "Original cancellation diagnostic"
        let missing = "observations/suite/missing"
        let lost = try peer.native(missing + "/coverage/go")
        try #require(try peer.invoke(lost, "right") == 0)
        let interrupted = try peer.record("suite/missing()", directory: missing)
        let counter = try #require(try CoverageIO.files(lost, prefix: "covcounters.").first)
        try CoverageIO.remove(counter)
        let marker = try #require(try CoverageIO.files(lost, prefix: "invocation.").first)
        // An expected defect leaves xUnit green but exercises a distinct non-passing path.
        let knownDirectory = "observations/suite/known"
        let knownNative = try peer.native(knownDirectory + "/coverage/go")
        try #require(try peer.invoke(knownNative, "fail") == 7)
        let known = try peer.record("suite/known()", directory: knownDirectory)
        let issues = CoverageIssueSidecar(cases: [
            CoverageIssueCase(suite: "suite", test: "known", caseNumber: nil, knownIssues: 1)
        ])
        try JSONEncoder().encode(issues).write(
            to: peer.run.appendingPathComponent(CoverageIssueSidecar.filename)
        )
        try peer.records([pass, red, interrupted, known])
        try peer.attempt(exit: 1)
        try peer.write(
            "run/test-results.xml",
            #"<testsuite><testcase classname="suite" name="pass()"/><testcase classname="suite" name="cancel()"><failure/></testcase><testcase classname="suite" name="missing()"><failure/></testcase><testcase classname="suite" name="known()"/></testsuite>"#
        )
        try #require(try cliCollector.finishCapture(control: nil) == 1)
        try FileManager.default.moveItem(at: peer.run, to: cli)
        let fullManifest = full.appendingPathComponent("coverage/source.json")
        let cliManifest = cli.appendingPathComponent("coverage/source.json")
        let originalFullManifest = try Data(contentsOf: fullManifest)
        let originalCLIManifest = try Data(contentsOf: cliManifest)
        let fullSource = try CoverageIO.read(fullManifest)
        let cliSource = try CoverageIO.read(cliManifest)
        let fullBinary = full.appendingPathComponent("coverage/bin/wendy")
        let cliBinary = cli.appendingPathComponent("coverage/bin/wendy")
        let fullHash = try CoverageIO.sha256(file: fullBinary)
        let cliHash = try CoverageIO.sha256(file: cliBinary)
        let fullReceipt = try #require(
            (fullSource["binaries"] as? [String: [String: String]])?["wendy"]
        )
        let cliReceipt = try #require(
            (cliSource["binaries"] as? [String: [String: String]])?["wendy"]
        )
        #expect(fullReceipt["sha256"] == fullHash)
        #expect(cliReceipt["sha256"] == cliHash)
        #expect(fullHash != cliHash)
        #expect(fullReceipt["buildInfo"]?.contains("-trimpath=true") == false)
        #expect(cliReceipt["buildInfo"]?.contains("-trimpath=true") == false)
        try CLIOnlyCoverage.validate(cliSource, against: fullSource)
        // A genuine build-setting difference at this same revision still rejects.
        try cliCollector.prepare(managed: false)
        _ = try peer.native("coverage/bin")
        _ = try CoverageIO.command(
            [
                "go", "build", "-cover", "-covermode=atomic", "-tags=e2e_coverage", "-ldflags=-s",
                "-o", peer.cli.path, "./go/cmd/wendy",
            ],
            cwd: peer.repo
        )
        try cliCollector.startCapture(control: nil)
        let stripped = try peer.source
        let strippedInfo = try #require(
            (stripped["binaries"] as? [String: [String: String]])?["wendy"]?["buildInfo"]
        )
        #expect(strippedInfo.contains("-ldflags=-s"))
        #expect(throws: (any Error).self) {
            try CLIOnlyCoverage.validate(stripped, against: fullSource)
        }
        try checkMetadataRejections(cliSource, fullSource)
        let expected = try f.native("expected")
        _ = try GoCoverage.profile(
            [full, cli].map { $0.appendingPathComponent(directory + "/coverage/go") },
            destination: expected,
            source: fullSource
        )
        let expectedProfile = try Data(contentsOf: expected.appendingPathComponent("coverage.out"))
        for (index, inputs) in [[full, cli], [cli, full]].enumerated() {
            let out = f.repo.appendingPathComponent("run-output-\(index)")
            var command = try AggregateCommand.parse(
                ["--repo", f.repo.path, "--output-dir", out.path] + inputs.map(\.path)
            )
            #expect(throws: ExitCode.failure) { try command.run() }
            let coverage = out.appendingPathComponent("swift.123/coverage")
            let summary = try CoverageIO.read(coverage.appendingPathComponent("summary.json"))
            #expect(summary["status"] as? String == "incomplete")
            let originalErrors = try #require(
                (CoverageIO.read(cli.appendingPathComponent("coverage/summary.json"))["errors"]
                    as? [String])
            )
            #expect(originalErrors.first == "Original cancellation diagnostic")
            #expect(originalErrors.contains { $0.contains(marker.lastPathComponent) })
            #expect(summary["errors"] as? [String] == originalErrors)
            let recorded = try CoverageIO.records(cli.appendingPathComponent("coverage/tests.json"))
            #expect(recorded.filter { $0["testExitStatus"] as? Int == 1 }.count == 2)
            let knownRecord = try #require(
                recorded.first { $0["test"] as? String == "suite/known()" }
            )
            #expect(knownRecord["testExitStatus"] as? Int == 0)
            #expect(knownRecord["knownIssues"] as? Int == 1)
            #expect(knownRecord["passingOnlyEligible"] as? Bool == false)
            let run = coverage.deletingLastPathComponent()
            let pkg = f.product.appendingPathComponent("swift/WendyE2ETests")
            var renderer = try ReportCommand.parse([
                "--package-dir", pkg.path, "--tests-dir",
                f.repo.appendingPathComponent("swift/WendyE2ETests/Tests/WendyE2ETests").path,
                "--repo", f.repo.path, "--run-dir", run.path,
            ])
            try renderer.run()
            let html = try String(
                contentsOf: run.appendingPathComponent("index.html"),
                encoding: .utf8
            )
            #expect(html.contains("statements from passing intervals"))
            #expect(html.contains("coverage/source.html"))
            #expect(CoverageIO.exists(coverage.appendingPathComponent("source.html")))
            #expect(
                try Data(contentsOf: coverage.appendingPathComponent("coverage.out"))
                    == expectedProfile
            )
            #expect(
                try Data(contentsOf: coverage.appendingPathComponent("source.json"))
                    == originalFullManifest
            )
            #expect(try Data(contentsOf: fullManifest) == originalFullManifest)
            #expect(try Data(contentsOf: cliManifest) == originalCLIManifest)
        }
        // A missing eligibility flag must not promote the exit-zero known issue.
        let journal = cli.appendingPathComponent("coverage/tests.json")
        let originalJournal = try Data(contentsOf: journal)
        var rows = try CoverageIO.records(journal)
        let knownIndex = try #require(rows.firstIndex { $0["test"] as? String == "suite/known()" })
        rows[knownIndex].removeValue(forKey: "passingOnlyEligible")
        try CoverageIO.write(rows, to: journal)
        let altered = f.repo.appendingPathComponent("run-missing-eligibility")
        var reaggregate = try AggregateCommand.parse([
            "--repo", f.repo.path, "--output-dir", altered.path, full.path, cli.path,
        ])
        #expect(throws: ExitCode.failure) { try reaggregate.run() }  // Original cancellation.
        #expect(
            try Data(contentsOf: altered.appendingPathComponent("swift.123/coverage/coverage.out"))
                == expectedProfile
        )

        // Neither a forged clean journal nor a numeric 1 in place of a Boolean is sufficient.
        rows[knownIndex]["passingOnlyEligible"] = true
        rows[knownIndex]["knownIssues"] = 0
        let passIndex = try #require(rows.firstIndex { $0["test"] as? String == "suite/pass()" })
        rows[passIndex]["passingOnlyEligible"] = 1
        try CoverageIO.write(rows, to: journal)
        let contradicted = try AggregateCoverageAttempt(input: cli, repo: f.repo)
        defer { try? CoverageIO.remove(contradicted.scratch) }
        #expect(contradicted.passingNatives.isEmpty)

        // A journal with valid clean metadata still needs a successful native xUnit result.
        try originalJournal.write(to: journal)
        let xml = cli.appendingPathComponent("test-results.xml")
        let originalXML = try Data(contentsOf: xml)
        try String(decoding: originalXML, as: UTF8.self)
            .replacingOccurrences(
                of: #"name="pass()"/>"#,
                with: #"name="pass()"><failure/></testcase>"#
            )
            .write(to: xml, atomically: true, encoding: .utf8)
        let failedPass = try AggregateCoverageAttempt(input: cli, repo: f.repo)
        defer { try? CoverageIO.remove(failedPass.scratch) }
        #expect(failedPass.passingNatives.isEmpty)
        try originalXML.write(to: xml)

        let sidecar = cli.appendingPathComponent(CoverageIssueSidecar.filename)
        let storedIssues = try Data(contentsOf: sidecar)
        try CoverageIO.remove(sidecar)
        let missingSidecar = try AggregateCoverageAttempt(input: cli, repo: f.repo)
        defer { try? CoverageIO.remove(missingSidecar.scratch) }
        #expect(missingSidecar.passingNatives.isEmpty)
        try storedIssues.write(to: sidecar)
        let greenOut = f.repo.appendingPathComponent("run-green")
        var greenCommand = try AggregateCommand.parse([
            "--repo", f.repo.path, "--output-dir", greenOut.path, green.path, full.path,
        ])
        try greenCommand.run()
        let greenCoverage = greenOut.appendingPathComponent("swift.123/coverage")
        let greenSummary = try CoverageIO.read(greenCoverage.appendingPathComponent("summary.json"))
        #expect(greenSummary["status"] as? String == "collected")
        #expect(
            try Data(contentsOf: greenCoverage.appendingPathComponent("coverage.out"))
                == expectedProfile
        )
        func statements(_ folder: URL) throws -> Int {
            let summary = try CoverageIO.read(folder.appendingPathComponent("summary.json"))
            return try #require((summary["summary"] as? [String: Any])?["statements"] as? Int)
        }
        let fullTotal = try statements(greenCoverage.appendingPathComponent("targets/managed"))
        #expect(try statements(greenCoverage) == fullTotal)
        #expect(try statements(greenCoverage.appendingPathComponent("targets/chat")) < fullTotal)
        // Each corrupted profile below is a temporary derived copy of valid native inputs.
        let a = try AggregateCoverageAttempt(input: full, repo: f.repo)
        let c = try AggregateCoverageAttempt(input: green, repo: f.repo)
        defer {
            try? CoverageIO.remove(a.scratch)
            try? CoverageIO.remove(c.scratch)
        }
        let file = c.scratch.appendingPathComponent("coverage/coverage.out")
        let lines = try CoverageIO.lines(String(contentsOf: file, encoding: .utf8))
        for changed in [
            Array(lines.dropLast()),
            Array(lines.dropLast()) + [String(lines.last!.split(separator: " ")[0]) + " 999 0"],
        ] {
            try (changed.joined(separator: "\n") + "\n").write(
                to: file,
                atomically: true,
                encoding: .utf8
            )
            #expect(throws: (any Error).self) {
                try CLIOnlyCoverage.profile(
                    [a, c],
                    reference: a,
                    destination: f.repo.appendingPathComponent("run-rejected")
                )
            }
            #expect(!CoverageIO.exists(f.repo.appendingPathComponent("run-rejected/coverage.out")))
        }
        var invalid = fullSource
        invalid["counterMode"] = "count"
        try CoverageIO.write(invalid, to: full.appendingPathComponent("coverage/source.json"))
        let out = f.repo.appendingPathComponent("run-bad-mode")
        var rejected = try AggregateCommand.parse([
            "--repo", f.repo.path, "--output-dir", out.path, cli.path, full.path,
        ])
        #expect(throws: ExitCode.failure) { try rejected.run() }
        let smaller = out.appendingPathComponent("swift.123/coverage")
        #expect(!CoverageIO.exists(smaller.appendingPathComponent("coverage.out")))
        #expect(
            try CoverageIO.read(smaller.appendingPathComponent("summary.json"))["summary"] == nil
        )
    }

    private func checkMetadataRejections(_ cli: [String: Any], _ full: [String: Any]) throws {
        var binaries = cli["binaries"] as! [String: [String: Any]]
        var changes: [(String, Any)] = [
            ("revision", String(repeating: "0", count: 40)),
            ("sourceID", String(repeating: "0", count: 64)),
            ("counterMode", "count"), ("packages", ["other": ["foreign"]]),
            ("packages", ["wendy": ["unrelated"]]),
        ]
        binaries["wendy"]!["sha256"] = "invalid-digest"
        changes.append(("binaries", binaries))
        var files = cli["files"] as! [String: [String: Any]]
        let key = try #require(files.keys.sorted().first)
        files[key]!["generated"] = !(files[key]!["generated"] as! Bool)
        changes.append(("files", files))
        files.removeValue(forKey: key)
        changes.append(("files", files))
        for (key, value) in changes {
            var changed = cli
            changed[key] = value
            #expect(throws: (any Error).self) {
                try CLIOnlyCoverage.validate(changed, against: full)
            }
        }
    }
}
