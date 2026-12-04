import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct `run overview` {
    @Test
    func
        `an unexpected pass remains red across retries and an independent failure keeps precedence`()
        throws
    {
        let run = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: run) }
        let suite = "wendy device info"
        let test = "prints JSON device information"
        for attempt in ["0001", "0002", "0003"] {
            let artifacts = run.appendingPathComponent("attempts/linux/\(attempt)")
            let observation = run.appendingPathComponent(
                "observations/device/info/linux/\(attempt)"
            )
            for url in [artifacts, observation] {
                try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
            }
            try writeTestMetadata(to: observation)
            try writeXUnitResult(
                to: artifacts,
                status: attempt == "0001" ? .passed : .failed("native failure"),
                duration: 0.1
            )
            let row = NativeIssueCase(
                suite: suite,
                test: test,
                caseNumber: 1,
                knownAssertions: 1,
                unexpectedAssertions: attempt == "0001" ? 0 : 1,
                otherFailures: attempt == "0003" ? 1 : 0
            )
            try JSONEncoder().encode(NativeIssues(cases: [row])).write(
                to: artifacts.appendingPathComponent(NativeIssues.filename)
            )
        }
        let overview = try writeRunOverview(in: run)
        #expect(overview.summary.knownAssertions == 3)
        #expect(overview.summary.unexpectedAssertions == 2)
        #expect(overview.summary.passed == 0)
        #expect(overview.summary.failed == 1)
        let failure = try #require(overview.noteworthy.deterministicFailures.first)
        #expect(failure.attempts.map(\.status) == [.known, .unexpected, .failed])
        #expect(failure.attempts.last?.detail == "native failure")
    }

    @Test
    func `archived draft artifacts read back with canonical counts and states`() throws {
        let run = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: run) }
        try FileManager.default.createDirectory(at: run, withIntermediateDirectories: true)
        let oldCase = #"{"suite":"suite","test":"test","knownIssues":2,"unexpectedPasses":1,"otherFailures":0}"#
        let sidecar = #"{"cases":[\#(oldCase)]}"#
        try sidecar.write(to: run.appendingPathComponent(NativeIssues.filename), atomically: true, encoding: .utf8)
        let stored = try #require(try NativeIssues.load(at: run).cases.first)
        #expect(stored.knownAssertions == 2 && stored.unexpectedAssertions == 1)

        let overview = #"""
            {
              "schema":"wendy.e2e.overview.v1","generatedAt":"2026-12-01T00:00:00Z",
              "summary":{"tests":1,"testTargets":2,"attemptResults":3,"commands":0,"knownIssueTests":1,"knownIssues":2,"unexpectedPasses":1,"passed":0,"flaked":0,"failed":1,"skipped":0,"unknown":0},
              "targets":[{"name":"a","outcome":"KNOWN_ISSUE","attempts":1,"tests":1,"knownIssueTests":1,"passed":0,"flaked":0,"failed":0,"skipped":0,"unknown":0}],
              "noteworthy":{"flakes":[],"unknowns":[],"deterministicFailures":[{"suite":"suite","test":"test","target":"b","outcome":"FAILED","attempts":[
                {"attempt":"1","status":"KNOWN_ISSUE","artifacts":{}},
                {"attempt":"2","status":"UNEXPECTED_PASS","unexpectedPasses":1,"artifacts":{},"detail":"UNEXPECTED_PASS"}]}]},
              "nativeIssueAttempts":[{"target":"b","attempt":"2","cases":[\#(oldCase)]}]
            }
            """#
        try overview.write(to: runOverviewURL(in: run), atomically: true, encoding: .utf8)
        let current = try #require(try loadRunOverview(in: run))
        #expect(current.summary.knownTests == 1 && current.summary.knownAssertions == 2)
        #expect(current.targets.first?.outcome == .known && current.targets.first?.knownTests == 1)
        let attempts = try #require(current.noteworthy.deterministicFailures.first?.attempts)
        #expect(attempts.map(\.status) == [.known, .unexpected])
        #expect(attempts.last?.unexpectedAssertions == 1)
        #expect(attempts.last?.detail == "UNEXPECTED_PASS")
        #expect(current.nativeIssueAttempts?.first?.cases.first?.unexpectedAssertions == 1)
        let encoded = String(decoding: try JSONEncoder().encode(current), as: UTF8.self)
        #expect(encoded.contains(#""status":"UNEXPECTED""#))
        #expect(!encoded.contains("KNOWN_ISSUE") && !encoded.contains("knownIssues"))

        let coverage = run.appendingPathComponent("tests.json")
        try #"[{"test":"test","status":"collected","sourceID":"id","knownIssues":2,"unexpectedPasses":1,"passingOnlyEligible":false}]"#
            .write(to: coverage, atomically: true, encoding: .utf8)
        let record = try #require(try CoverageIO.records(coverage).first)
        #expect(record["knownAssertions"] as? Int == 2 && record["unexpectedAssertions"] as? Int == 1)
        #expect(record["knownIssues"] == nil && record["passingOnlyEligible"] as? Bool == false)
    }

    @Test
    func `reads typed Swift Testing issues and refuses an incomplete final product`() throws {
        let root = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: root) }
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        let stream = root.appendingPathComponent("events")
        let start = #"{"version":0,"kind":"event","payload":{"kind":"runStarted"}}"#
        let end = #"{"version":0,"kind":"event","payload":{"kind":"runEnded"}}"#
        // Reduced ABI v0 records. Both names exercise separators inside backticks.
        let suite = "Tests.`Suite/with.dot`"
        let name = "`test/with.dot`(_:)"
        let id = "\(suite)/\(name)/Controls.swift:3:2"
        let records = [
            start, end,
            #"{"version":0,"kind":"test","payload":{"kind":"suite","id":"\#(suite)","name":"`Suite/with.dot`"}}"#,
            #"{"version":0,"kind":"test","payload":{"kind":"function","id":"\#(id)","name":"\#(name)","_testCases":[{"id":"a"},{"id":"b"}]}}"#,
            start,
            #"{"version":0,"kind":"event","payload":{"kind":"issueRecorded","testID":"\#(id)","_testCase":{"id":"a"},"issue":{"isKnown":true},"messages":[{"symbol":"passWithKnownIssue","text":"Expectation failed: x"}]}}"#,
            #"{"version":0,"kind":"event","payload":{"kind":"issueRecorded","testID":"\#(id)","_testCase":{"id":"b"},"issue":{"isKnown":false},"messages":[{"symbol":"fail","text":"Known issue was not recorded"}]}}"#,
            #"{"version":0,"kind":"event","payload":{"kind":"issueRecorded","testID":"\#(id)","_testCase":{"id":"b"},"issue":{"isKnown":false},"messages":[{"symbol":"fail","text":"Issue recorded"},{"symbol":"details","text":"Known issue was not recorded"}]}}"#,
            end,
        ]
        try records.joined(separator: "\n").write(to: stream, atomically: true, encoding: .utf8)
        let cases = try NativeIssues.read(stream: stream).cases
        #expect(cases.allSatisfy { $0.suite == "Suite/with.dot" && $0.test == name })
        #expect(cases.map(\.caseNumber) == [1, 2])
        #expect(cases.map(\.knownAssertions) == [1, 0])
        #expect(cases.map(\.unexpectedAssertions) == [0, 1])
        #expect(cases.map(\.otherFailures) == [0, 1])
        for bad in [
            records.dropLast().joined(separator: "\n"),
            (records + [records[2]]).joined(separator: "\n"),
            #"{"version":1,"kind":"event","payload":{"kind":"runStarted"}}"#,
        ] {
            try bad.write(to: stream, atomically: true, encoding: .utf8)
            #expect(throws: (any Error).self) { try NativeIssues.read(stream: stream) }
        }
    }

    @Test
    func `keeps noteworthy evidence without duplicating suite content`() throws {
        let rootURL = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        let suiteURL =
            runURL
            .appendingPathComponent("observations", isDirectory: true)
            .appendingPathComponent("wendy-device-info", isDirectory: true)
        let testURL = suiteURL.appendingPathComponent(
            "prints-json-device-information",
            isDirectory: true
        )
        let targetURL = testURL.appendingPathComponent("macos-to-rpi", isDirectory: true)
        let attemptOneObservationURL = targetURL.appendingPathComponent("0001", isDirectory: true)
        let attemptTwoObservationURL = targetURL.appendingPathComponent("0002", isDirectory: true)
        let attemptArtifactsRootURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent("macos-to-rpi", isDirectory: true)
        let attemptOneURL = attemptArtifactsRootURL.appendingPathComponent(
            "0001",
            isDirectory: true
        )
        let attemptTwoURL = attemptArtifactsRootURL.appendingPathComponent(
            "0002",
            isDirectory: true
        )

        try FileManager.default.createDirectory(
            at: attemptOneObservationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: attemptTwoObservationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: attemptOneURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: attemptTwoURL,
            withIntermediateDirectories: true
        )

        try writeXUnitResult(
            to: attemptOneURL,
            status: .failed("device did not respond"),
            duration: 1.25
        )
        try writeXUnitResult(to: attemptTwoURL, status: .passed, duration: 0.75)
        try writeTestMetadata(to: attemptOneObservationURL)
        try writeTestMetadata(to: attemptTwoObservationURL)
        try "# Recording\n\n## Command 1\n".write(
            to: attemptOneObservationURL.appendingPathComponent("recording.md"),
            atomically: true,
            encoding: .utf8
        )

        let overview = try writeRunOverview(in: runURL)
        let overviewData = try Data(contentsOf: runOverviewURL(in: runURL))
        let overviewJSON = String(data: overviewData, encoding: .utf8) ?? ""

        #expect(overview.schema == "wendy.e2e.overview.v1")
        #expect(!overviewJSON.contains("\"suites\""))
        #expect(overview.summary.tests == 1)
        #expect(overview.summary.testTargets == 1)
        #expect(overview.summary.attemptResults == 2)
        #expect(overview.summary.commands == 1)
        #expect(overview.summary.flaked == 1)
        #expect(overview.noteworthy.flakes.count == 1)

        let flake = overview.noteworthy.flakes[0]
        #expect(flake.suite == "wendy-device-info")
        #expect(flake.test == "prints-json-device-information")
        #expect(flake.target == "macos-to-rpi")
        #expect(flake.attempts.map { $0.status } == [.failed, .passed])
        #expect(flake.attempts.first?.durationSeconds == 1.25)
    }

    @Test
    func `marks failed attempt artifacts without observations as failed targets`() throws {
        let rootURL = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        let attemptURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent("macos-jetson-orin-nano", isDirectory: true)
            .appendingPathComponent("0001", isDirectory: true)

        try FileManager.default.createDirectory(at: attemptURL, withIntermediateDirectories: true)
        try """
        {
          "exitStatus": 1
        }
        """.write(
            to: attemptURL.appendingPathComponent("attempt.json"),
            atomically: true,
            encoding: .utf8
        )

        let overview = try writeRunOverview(in: runURL)

        #expect(overview.summary.tests == 0)
        #expect(overview.summary.testTargets == 0)
        #expect(overview.summary.attemptResults == 1)
        #expect(overview.summary.failed == 1)
        #expect(overview.summary.unknown == 0)
        #expect(overview.targets.count == 1)

        let target = try #require(overview.targets.first)
        #expect(target.name == "macos-jetson-orin-nano")
        #expect(target.outcome == .failed)
        #expect(target.attempts == 1)
        #expect(target.tests == 0)
        #expect(target.failed == 1)
        #expect(target.unknown == 0)
        #expect(overview.noteworthy.deterministicFailures.isEmpty)
    }

    @Test
    func `collapses truncated xunit attempts into one infrastructure failure`() throws {
        let rootURL = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        let target = "local-ubuntu-24"
        let attempt = "0001"
        let firstObservationURL =
            runURL
            .appendingPathComponent("observations", isDirectory: true)
            .appendingPathComponent("wendy-device-info", isDirectory: true)
            .appendingPathComponent("prints-human-readable-device-information", isDirectory: true)
            .appendingPathComponent(target, isDirectory: true)
            .appendingPathComponent(attempt, isDirectory: true)
        let secondObservationURL =
            runURL
            .appendingPathComponent("observations", isDirectory: true)
            .appendingPathComponent("wendy-device-camera-view", isDirectory: true)
            .appendingPathComponent("prints-command-help", isDirectory: true)
            .appendingPathComponent(target, isDirectory: true)
            .appendingPathComponent(attempt, isDirectory: true)
        let attemptURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent(target, isDirectory: true)
            .appendingPathComponent(attempt, isDirectory: true)

        try FileManager.default.createDirectory(
            at: firstObservationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: secondObservationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(at: attemptURL, withIntermediateDirectories: true)
        try writeTestMetadata(to: firstObservationURL)
        try writeTestMetadata(
            to: secondObservationURL,
            sourceFilePath: "Tests/WendyE2ETests/WendyDeviceCameraViewTests.swift",
            sourceFileName: "WendyDeviceCameraViewTests",
            suiteName: "wendy device camera view",
            testName: "prints command help"
        )
        try """
        <?xml version="1.0" encoding="UTF-8"?>
        <testsuites>
        """.write(
            to: attemptURL.appendingPathComponent("test-results-swift-testing.xml"),
            atomically: true,
            encoding: .utf8
        )

        let overview = try writeRunOverview(in: runURL)

        #expect(overview.summary.tests == 0)
        #expect(overview.summary.testTargets == 0)
        #expect(overview.summary.attemptResults == 1)
        #expect(overview.summary.failed == 1)
        #expect(overview.summary.unknown == 0)
        #expect(overview.noteworthy.unknowns.isEmpty)

        let targetOverview = try #require(overview.targets.first)
        #expect(targetOverview.name == target)
        #expect(targetOverview.outcome == .failed)
        #expect(targetOverview.failed == 1)
        #expect(targetOverview.unknown == 0)
    }

    @Test
    func `uses test metadata to distinguish duplicate test names`() throws {
        let rootURL = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        let target = "macos-to-rpi"
        let attempt = "0001"
        let firstObservationURL =
            runURL
            .appendingPathComponent("observations", isDirectory: true)
            .appendingPathComponent("first-file", isDirectory: true)
            .appendingPathComponent("same-name", isDirectory: true)
            .appendingPathComponent(target, isDirectory: true)
            .appendingPathComponent(attempt, isDirectory: true)
        let secondObservationURL =
            runURL
            .appendingPathComponent("observations", isDirectory: true)
            .appendingPathComponent("second-file", isDirectory: true)
            .appendingPathComponent("same-name", isDirectory: true)
            .appendingPathComponent(target, isDirectory: true)
            .appendingPathComponent(attempt, isDirectory: true)
        let attemptURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent(target, isDirectory: true)
            .appendingPathComponent(attempt, isDirectory: true)

        try FileManager.default.createDirectory(
            at: firstObservationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: secondObservationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(at: attemptURL, withIntermediateDirectories: true)
        try writeTestMetadata(
            to: firstObservationURL,
            sourceFilePath: "Tests/WendyE2ETests/FirstTests.swift",
            sourceFileName: "FirstTests",
            suiteName: "first suite",
            testName: "same name"
        )
        try writeTestMetadata(
            to: secondObservationURL,
            sourceFilePath: "Tests/WendyE2ETests/SecondTests.swift",
            sourceFileName: "SecondTests",
            suiteName: "second suite",
            testName: "same name"
        )
        try """
        <?xml version="1.0" encoding="UTF-8"?>
        <testsuite tests="2">
          <testcase classname="WendyE2ETests.`first suite`" name="same name()" time="0.1" />
          <testcase classname="WendyE2ETests.`second suite`" name="same name()" time="0.2"><failure message="nope" /></testcase>
        </testsuite>
        """.write(
            to: attemptURL.appendingPathComponent("test-results.xml"),
            atomically: true,
            encoding: .utf8
        )

        let overview = try writeRunOverview(in: runURL)

        #expect(overview.summary.tests == 2)
        #expect(overview.summary.passed == 1)
        #expect(overview.summary.failed == 1)
        #expect(overview.summary.unknown == 0)
        #expect(overview.noteworthy.deterministicFailures.count == 1)
        #expect(overview.noteworthy.deterministicFailures.first?.suite == "second-file")
    }

    @Test
    func `renders AI review issues without a failed outcome section`() throws {
        let rootURL = e2eTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        let suiteURL =
            runURL
            .appendingPathComponent("observations", isDirectory: true)
            .appendingPathComponent("wendy-device-info", isDirectory: true)
        let testURL = suiteURL.appendingPathComponent(
            "prints-json-device-information",
            isDirectory: true
        )
        let targetURL = testURL.appendingPathComponent("macos-to-rpi", isDirectory: true)
        let attemptObservationURL = targetURL.appendingPathComponent("0001", isDirectory: true)
        let attemptURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent("macos-to-rpi", isDirectory: true)
            .appendingPathComponent("0001", isDirectory: true)

        try FileManager.default.createDirectory(
            at: attemptObservationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: attemptURL,
            withIntermediateDirectories: true
        )
        try writeXUnitResult(
            to: attemptURL,
            status: .failed("Unauthorized"),
            duration: 2.0
        )
        try writeTestMetadata(to: attemptObservationURL)
        try "# Recording\n".write(
            to: attemptObservationURL.appendingPathComponent("recording.md"),
            atomically: true,
            encoding: .utf8
        )
        try writeTestReview(in: testURL)

        _ = try writeRunOverview(in: runURL)
        try writeE2EReviewAggregate(in: runURL)

        let markdown = try String(
            contentsOf: runURL.appendingPathComponent("review.md"),
            encoding: .utf8
        )

        #expect(!markdown.contains("## Failed and flaked tests"))
        #expect(!markdown.contains("### 🛑 `wendy-device-info/prints-json-device-information`"))
        #expect(markdown.contains("### 🛑 Agent rejected CLI auth"))
        #expect(!markdown.contains("### 🛑 Error Agent rejected CLI auth"))
        #expect(markdown.contains("The target rejected an otherwise valid authenticated request."))
        #expect(
            !markdown.contains(
                "🛑 Error: The target rejected an otherwise valid authenticated request."
            )
        )
        #expect(!markdown.contains("Fail: Agent rejected CLI auth"))
    }
}

private func writeTestMetadata(
    to observationURL: URL,
    sourceFilePath: String = "Tests/WendyE2ETests/WendyDeviceInfoTests.swift",
    sourceFileName: String = "WendyDeviceInfoTests",
    suiteName: String = "wendy device info",
    testName: String = "prints JSON device information"
) throws {
    let metadata = E2ETestMetadata(
        schema: e2eTestMetadataSchemaID,
        sourceFilePath: sourceFilePath,
        sourceFileName: sourceFileName,
        suiteName: suiteName,
        testName: testName,
        functionName: "`\(testName)`()",
        line: 12
    )
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
    try encoder.encode(metadata).write(
        to: observationURL.appendingPathComponent(e2eTestMetadataFileName),
        options: .atomic
    )
}

private func writeTestReview(in testURL: URL) throws {
    let reviewURL = testURL.appendingPathComponent("review.default", isDirectory: true)
    try FileManager.default.createDirectory(at: reviewURL, withIntermediateDirectories: true)
    let reviewMarkdown = [
        "---",
        "{",
        "  \"schema\": \"wendy.e2e.review.v1\",",
        "  \"title\": \"Agent rejected CLI auth\",",
        "  \"scope\": \"test\",",
        "  \"reviewer\": \"default\",",
        "  \"severity\": \"fail\",",
        "  \"confidence\": \"high\"",
        "}",
        "---",
        "# Agent rejected CLI auth",
        "",
        "🛑 Error: The target rejected an otherwise valid authenticated request.",
        "Recheck the agent auth state before rerunning this route.",
        "",
        "## Details",
        "",
        "The failing attempt returned `Unauthorized` while using the same fixture.",
        "",
    ].joined(separator: "\n")
    try reviewMarkdown.write(
        to: reviewURL.appendingPathComponent("agent-rejected-cli-auth.md"),
        atomically: true,
        encoding: .utf8
    )
}

private func e2eTemporaryDirectory() -> URL {
    URL(fileURLWithPath: NSTemporaryDirectory(), isDirectory: true)
        .appendingPathComponent("wendy-e2e-cli-tests-\(UUID().uuidString)", isDirectory: true)
}

private enum XUnitStatus {
    case passed
    case failed(String)
}

private func writeXUnitResult(
    to attemptURL: URL,
    status: XUnitStatus,
    duration: Double
) throws {
    let result: String
    switch status {
    case .passed:
        result = xUnitTestCase(duration: duration, body: nil)
    case .failed(let message):
        result = xUnitTestCase(duration: duration, body: "<failure message=\"\(message)\" />")
    }

    let xml =
        "<?xml version=\"1.0\" encoding=\"UTF-8\"?>"
        + "<testsuite tests=\"1\">\(result)</testsuite>"
    try xml.write(
        to: attemptURL.appendingPathComponent("test-results.xml"),
        atomically: true,
        encoding: .utf8
    )
}

private func xUnitTestCase(duration: Double, body: String?) -> String {
    let attributes =
        "classname=\"WendyE2ETests.`wendy device info`\" "
        + "name=\"prints JSON device information()\" "
        + "time=\"\(duration)\""
    guard let body else {
        return "<testcase \(attributes) />"
    }
    return "<testcase \(attributes)>\(body)</testcase>"
}
