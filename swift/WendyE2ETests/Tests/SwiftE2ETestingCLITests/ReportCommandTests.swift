import ArgumentParser
import Foundation
import Testing

@testable import SwiftE2ETestingCLI

#if os(Windows)
    import WinSDK
#elseif canImport(Darwin)
    import Darwin
#elseif canImport(Glibc)
    import Glibc
#endif

@Suite
struct `report command` {
    @Test
    func `escapes target names in overview HTML`() throws {
        let rootURL = temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let packageURL = rootURL.appendingPathComponent(
            "TestedRepo/swift/WendyE2ETests",
            isDirectory: true
        )
        let testsURL = packageURL.appendingPathComponent("Tests", isDirectory: true)
        let supportURL = packageURL.appendingPathComponent("Support", isDirectory: true)
        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        let attemptArtifactsURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent("macos-to-<img src=x onerror=\"alert(1)\">", isDirectory: true)
            .appendingPathComponent("attempt-1", isDirectory: true)
        let observationURL =
            runURL
            .appendingPathComponent("observations", isDirectory: true)
            .appendingPathComponent("report-security", isDirectory: true)
            .appendingPathComponent("escapes-malicious-target", isDirectory: true)
            .appendingPathComponent("macos-to-<img src=x onerror=\"alert(1)\">", isDirectory: true)
            .appendingPathComponent("attempt-1", isDirectory: true)
        let noObservationAttemptURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent("macos-to-no-observations", isDirectory: true)
            .appendingPathComponent("attempt-1", isDirectory: true)

        try FileManager.default.createDirectory(at: testsURL, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: supportURL, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(
            at: attemptArtifactsURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: observationURL,
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(
            at: noObservationAttemptURL,
            withIntermediateDirectories: true
        )
        try writeReportTestMetadata(to: observationURL)

        try """
        import Testing

        @Suite
        struct `report security` {
            @Test
            func `escapes malicious target`() async throws {}
        }
        """.write(
            to: testsURL.appendingPathComponent("ReportSecurityTests.swift"),
            atomically: true,
            encoding: .utf8
        )

        try """
        <?xml version="1.0" encoding="UTF-8"?>
        <testsuite tests="1" failures="0" skipped="0">
          <testcase classname="WendyE2ETests.`report security`" name="escapes malicious target()" time="0.01" />
        </testsuite>
        """.write(
            to: attemptArtifactsURL.appendingPathComponent("test-results.xml"),
            atomically: true,
            encoding: .utf8
        )

        try FileManager.default.copyItem(
            at: productionReportTemplateURL(),
            to: supportURL.appendingPathComponent("e2e-report.template.html")
        )

        var command = try ReportCommand.parse([
            "--package-dir", packageURL.path,
            "--run-dir", runURL.path,
        ])
        try command.run()

        let html = try String(
            contentsOf: runURL.appendingPathComponent("index.html"),
            encoding: .utf8
        )

        // Trusted templates and tested source identities must join the same
        // recorded outcomes even when they live in different package roots.
        let trustedPackage = rootURL.appendingPathComponent("TrustedPackage")
        try FileManager.default.createDirectory(
            at: trustedPackage.appendingPathComponent("Support"),
            withIntermediateDirectories: true
        )
        try FileManager.default.copyItem(
            at: productionReportTemplateURL(),
            to: trustedPackage.appendingPathComponent("Support/e2e-report.template.html")
        )
        var splitReport = try ReportCommand.parse([
            "--package-dir", trustedPackage.path,
            "--repo", rootURL.appendingPathComponent("TestedRepo").path,
            "--run-dir", runURL.path,
        ])
        try splitReport.run()
        let splitHTML = try String(
            contentsOf: runURL.appendingPathComponent("index.html"),
            encoding: .utf8
        )
        #expect(splitHTML == html)

        #expect(!html.contains("<img src=x onerror="))
        #expect(html.contains("macos-to-&lt;img src=x onerror=&quot;alert(1)&quot;&gt;"))
        #expect(html.contains("title=\"macos-to-&lt;img src=x onerror=&quot;alert(1)&quot;&gt;\""))
        #expect(html.contains("macos-to-no-observations"))
        #expect(html.contains("--background: #F1EEE7"))
        #expect(html.contains("--foreground: #171C23"))
        #expect(html.contains("--seafoam: #9FE2BF"))
        #expect(html.contains("font: 16px/1.6 \"Geist\""))
        #expect(html.contains("font-family: \"Geist Mono\""))
        #expect(html.contains("viewBox=\"0 0 749.97 181.81\""))
        #expect(html.contains("class=\"brand-mark\" role=\"img\" aria-label=\"Wendy\""))
        #expect(html.contains("Swift E2E · Run report"))
        #expect(html.contains(":where(a, button, input, summary):focus-visible"))
        #expect(!html.contains("fonts.googleapis.com"))
        #expect(!html.contains("<script src="))
        #expect(!html.contains("#000"))

        let reviewHTML = try String(
            contentsOf: runURL.appendingPathComponent("review.html"),
            encoding: .utf8
        )
        #expect(reviewHTML.contains("--background: #F1EEE7"))
        #expect(reviewHTML.contains("--foreground: #171C23"))
        #expect(reviewHTML.contains("font: 15px/1.55 \"Geist\""))
        #expect(reviewHTML.contains("font-family: \"Geist Mono\""))
    }

    @Test
    func `joins native outcomes across filtered attempts with optional recordings`() throws {
        let root = temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: root) }

        func write(_ contents: String, _ path: String) throws {
            let url = root.appendingPathComponent(path)
            try FileManager.default.createDirectory(
                at: url.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try contents.write(to: url, atomically: true, encoding: .utf8)
        }

        try write(
            """
            @Suite
            struct `report security` {
                @Test
                func `escapes malicious target`() {}
                @Test(arguments: [1, 2])
                func `matches response`(id: Int) {}
                @Test
                func unavailable() {}
                @Test
                func broken() {}
                @Test(.disabled("source trait"))
                func omitted() {}
            }
            """,
            "Tests/ReportSecurityTests.swift"
        )

        let first = "swift.filtered.local.0001"
        let retry = "swift.filtered.local.0002"
        // The retry passed its only native case but the process failed afterward.
        try write(#"{"exitStatus":1}"#, first + "/attempt.json")
        try write(#"{"exitStatus":1}"#, retry + "/attempt.json")
        let recording = first + "/observations/report-security/escapes-malicious-target"
        try write("# Recording\n\n## Command 1", recording + "/recording.md")
        try writeReportTestMetadata(to: root.appendingPathComponent(recording))
        let suite = "WendyE2ETests.`report security`"
        try write(
            """
            <testsuite>
              <testcase classname="\(suite)" name="`escapes malicious target`()"><failure message="first failure"/></testcase>
              <testcase classname="\(suite)" name="`matches response`(id:)" time="0.125"/>
              <testcase classname="\(suite)" name="unavailable()"><skipped>missing &amp; offline</skipped></testcase>
              <testcase classname="\(suite)" name="broken()"><error><![CDATA[unexpected <EOF>]]></error></testcase>
              <testcase classname="OtherTests.`report security`" name="omitted()"/>
            </testsuite>
            """,
            first + "/test-results.xml"
        )
        let other = "<testsuite><testcase classname=\"\(suite)\" name=\"omitted()\"/></testsuite>"
        try write(other, first + "/test-results-swift-testing.xml")
        try write(other, retry + "/test-results.raw.xml")
        try write(
            """
            <testsuite><testcase classname="\(suite)" name="`escapes malicious target`()"/></testsuite>
            """,
            retry + "/test-results-swift-testing.xml"
        )

        var aggregate = try AggregateCommand.parse([
            "--package-dir", root.path, "--output-dir", root.path,
            root.appendingPathComponent(retry).path, root.appendingPathComponent(first).path,
        ])
        try aggregate.run()
        let run = root.appendingPathComponent("swift.filtered")
        let overview = try #require(try loadRunOverview(in: run))
        #expect(overview.summary.tests == 4)
        #expect(overview.summary.attemptResults == 6)
        #expect(overview.summary.commands == 1)
        #expect(overview.summary.passed == 1)
        #expect(overview.summary.skipped == 1)
        #expect(overview.summary.failed == 2)
        #expect(overview.summary.flaked == 1)
        let flake = try #require(overview.noteworthy.flakes.first)
        #expect(flake.attempts.map(\.status) == [.failed, .passed])
        #expect(
            flake.attempts.map(\.artifacts.testResults) == [
                "attempts/local/0001/test-results.xml",
                "attempts/local/0002/test-results-swift-testing.xml",
            ]
        )
        #expect(flake.attempts.first?.artifacts.recording != nil)
        #expect(flake.attempts.last?.artifacts.recording == nil)
        #expect(
            overview.noteworthy.deterministicFailures.first?.attempts.first?.detail
                == "unexpected <EOF>"
        )

        var report = try ReportCommand.parse([
            "--package-dir", root.path, "--template", productionReportTemplateURL().path,
            "--run-dir", run.path,
        ])
        try report.run()
        let html = try String(contentsOf: run.appendingPathComponent("index.html"), encoding: .utf8)
        let cards = html.components(separatedBy: "<details class=\"test-details\" ").dropFirst()
        #expect(cards.count == 5)
        for (name, status) in [
            ("escapes malicious target", "flaked"), ("matches response", "pass"),
            ("unavailable", "skipped"), ("broken", "fail"), ("omitted", "unknown"),
        ] {
            let card = try #require(cards.first { $0.contains(" › " + name + "</span>") })
            #expect(card.hasPrefix("data-test-status=\"\(status)\""))
        }
        #expect(html.contains(#"aria-label="1 passed, 1 flaked, 2 failed, 1 skipped, 0 unknown""#))
        #expect(html.contains("first failure"))
        #expect(html.contains("missing &amp; offline"))
        #expect(html.contains("unexpected &lt;EOF&gt;"))
    }

    @Test
    func `renders failed target for failed attempt artifact without observations`() throws {
        let rootURL = temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let packageURL = rootURL.appendingPathComponent("Package", isDirectory: true)
        let testsURL = packageURL.appendingPathComponent("Tests", isDirectory: true)
        let supportURL = packageURL.appendingPathComponent("Support", isDirectory: true)
        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        let attemptURL =
            runURL
            .appendingPathComponent("attempts", isDirectory: true)
            .appendingPathComponent("macos-jetson-orin-nano", isDirectory: true)
            .appendingPathComponent("0001", isDirectory: true)

        try FileManager.default.createDirectory(at: testsURL, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: supportURL, withIntermediateDirectories: true)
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
        try """
        <!doctype html>
        <html>
          <body>
            {{TARGET_OVERVIEW}}
            <!-- Repeat this .card section once per test file. -->
            <footer></footer>
          </body>
        </html>
        """.write(
            to: supportURL.appendingPathComponent("e2e-report.template.html"),
            atomically: true,
            encoding: .utf8
        )

        var command = try ReportCommand.parse([
            "--package-dir", packageURL.path,
            "--run-dir", runURL.path,
        ])
        try command.run()

        let html = try String(
            contentsOf: runURL.appendingPathComponent("index.html"),
            encoding: .utf8
        )

        #expect(html.contains("macos-jetson-orin-nano"))
        #expect(html.contains(#"<span class="badge fail">Failed</span></td>"#))
        #expect(html.contains(#"aria-label="0 passed, 0 flaked, 1 failed, 0 skipped, 0 unknown""#))
        #expect(
            html.range(
                of: #"<td class="numeric">1</td>\s*<td class="numeric">0</td>"#,
                options: .regularExpression
            ) != nil
        )
    }
}

@Suite
struct `report Go coverage total` {
    @Test(
        arguments: [
            (#"{"status":"collected","summary":{"percent":1.8833638131730965}}"#, "1.883%", "2%"),
            (#"{"status":"collected","summary":{"percent":0}}"#, "0.000%", "0%"),
            (
                #"{"status":"incomplete","summary":{"percent":1.8833638131730965}}"#, "Incomplete",
                "Partial"
            ),
            (#"{"status":"no-data"}"#, "No data", "—"),
            (#"{"status":"collected","summary":{"percent":null}}"#, "Incomplete", "Partial"),
            (#"{"status":"collected","summary":{"percent":101}}"#, "Incomplete", "Partial"),
            (#"{"status":"collected","summary":{"percent":49.4999}}"#, "49.500%", "49%"),
            (#"{"status":"collected","summary":{"percent":49.5}}"#, "49.500%", "50%"),
            (nil, "Not collected", "—"),
        ] as [(String?, String, String)]
    )
    func `overview reads the attempt total and preserves honest missing states`(
        coverage: String?,
        expected: String,
        visible: String
    ) throws {
        try assertCoverageOverview(coverages: [coverage], expected: expected, visible: visible)
    }

    @Test
    func `overview does not average several attempts`() throws {
        try assertCoverageOverview(
            coverages: [
                #"{"status":"collected","summary":{"percent":20}}"#,
                #"{"status":"collected","summary":{"percent":80}}"#,
            ],
            expected: "Multiple attempts",
            visible: "—"
        )
    }
}

private func assertCoverageOverview(coverages: [String?], expected: String, visible: String) throws
{
    let rootURL = temporaryDirectory()
    defer { try? FileManager.default.removeItem(at: rootURL) }
    let packageURL = rootURL.appendingPathComponent("Package")
    let runURL = rootURL.appendingPathComponent("Run")
    let supportURL = packageURL.appendingPathComponent("Support")
    try FileManager.default.createDirectory(
        at: packageURL.appendingPathComponent("Tests"),
        withIntermediateDirectories: true
    )
    try FileManager.default.createDirectory(at: supportURL, withIntermediateDirectories: true)
    try FileManager.default.copyItem(
        at: productionReportTemplateURL(),
        to: supportURL.appendingPathComponent("e2e-report.template.html")
    )
    for (index, coverage) in coverages.enumerated() {
        let attempt = runURL.appendingPathComponent("attempts/ubuntu/\(index)")
        try FileManager.default.createDirectory(at: attempt, withIntermediateDirectories: true)
        let coverageField = coverage.map { ",\"coverage\":\($0)" } ?? ""
        try "{\"exitStatus\":0\(coverageField)}".write(
            to: attempt.appendingPathComponent("attempt.json"),
            atomically: true,
            encoding: .utf8
        )
    }
    var command = try ReportCommand.parse([
        "--package-dir", packageURL.path, "--run-dir", runURL.path,
    ])
    try command.run()
    let html = try String(contentsOf: runURL.appendingPathComponent("index.html"), encoding: .utf8)
    #expect(html.contains("<span title=\"\(expected)\">Total <b>\(visible)</b></span>"))
    #expect(!html.contains(">Diff <b>"))
    #expect(!html.contains("{{GO_COVERAGE_TOTAL}}"))
}

// setenv is process-wide, so these cases must not overlap. The other report tests
// do not assert on review.md's wording, so the variable cannot disturb them.
@Suite(.serialized)
struct `report review outcome` {
    @Test(
        arguments: [
            ("failure", true),
            ("skipped", true),
            ("success", false),
            (nil, false),
        ] as [(String?, Bool)]
    )
    func `comes from the environment`(outcome: String?, incomplete: Bool) throws {
        let rootURL = temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: rootURL) }

        let packageURL = rootURL.appendingPathComponent("Package", isDirectory: true)
        let supportURL = packageURL.appendingPathComponent("Support", isDirectory: true)
        let runURL = rootURL.appendingPathComponent("Run", isDirectory: true)
        try FileManager.default.createDirectory(
            at: packageURL.appendingPathComponent("Tests", isDirectory: true),
            withIntermediateDirectories: true
        )
        try FileManager.default.createDirectory(at: supportURL, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: runURL, withIntermediateDirectories: true)
        try FileManager.default.copyItem(
            at: productionReportTemplateURL(),
            to: supportURL.appendingPathComponent("e2e-report.template.html")
        )

        try setReviewOutcome(outcome)
        defer { try? setReviewOutcome(nil) }

        var command = try ReportCommand.parse([
            "--package-dir", packageURL.path,
            "--run-dir", runURL.path,
        ])
        try command.run()

        let review = try String(
            contentsOf: runURL.appendingPathComponent("review.md"),
            encoding: .utf8
        )
        #expect(review.contains("AI review did not complete") == incomplete)
        #expect(review.contains("No Swift E2E review issues were generated") == !incomplete)
    }
}

private func setReviewOutcome(_ outcome: String?) throws {
    let name = "WENDY_E2E_REVIEW_OUTCOME"
    #if os(Windows)
        let changed = name.withCString(encodedAs: UTF16.self) { name in
            if let outcome {
                outcome.withCString(encodedAs: UTF16.self) { value in
                    SetEnvironmentVariableW(name, value)
                }
            } else {
                SetEnvironmentVariableW(name, nil)
            }
        }
        guard changed != 0 else { throw NSError(domain: "SetEnvironmentVariableW", code: 1) }
    #else
        let changed: Int32
        if let outcome {
            changed = setenv(name, outcome, 1)
        } else {
            changed = unsetenv(name)
        }
        guard changed == 0 else { throw NSError(domain: "setenv", code: Int(changed)) }
    #endif
}

private func productionReportTemplateURL() -> URL {
    URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent()
        .deletingLastPathComponent()
        .deletingLastPathComponent()
        .appendingPathComponent("Support/e2e-report.template.html")
}

private func writeReportTestMetadata(to observationURL: URL) throws {
    let metadata = E2ETestMetadata(
        schema: e2eTestMetadataSchemaID,
        sourceFilePath: "Tests/ReportSecurityTests.swift",
        sourceFileName: "ReportSecurityTests",
        suiteName: "report security",
        testName: "escapes malicious target",
        functionName: "`escapes malicious target`()",
        line: 5
    )
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
    try encoder.encode(metadata).write(
        to: observationURL.appendingPathComponent(e2eTestMetadataFileName),
        options: .atomic
    )
}

private func temporaryDirectory() -> URL {
    URL(fileURLWithPath: NSTemporaryDirectory(), isDirectory: true)
        .appendingPathComponent("wendy-e2e-cli-tests-\(UUID().uuidString)", isDirectory: true)
}
