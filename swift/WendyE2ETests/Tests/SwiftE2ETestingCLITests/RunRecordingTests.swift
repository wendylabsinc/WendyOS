import ArgumentParser
import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct `native outcome recordings` {
    @Test(arguments: ["local", "review.local"], [false, true])
    func `retains dotted targets and explicit legacy identities`(
        target: String,
        legacy: Bool
    ) throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        func write(_ text: String, _ path: String) throws {
            let url = root.appendingPathComponent(path)
            try FileManager.default.createDirectory(
                at: url.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try text.write(to: url, atomically: true, encoding: .utf8)
        }
        let first = "swift.recordings.\(target).0001"
        let recording = first + "/observations/report-security/escapes-malicious-target"
        try write(
            """
            @Suite
            struct `report security` {
                @Test
                func `escapes malicious target`() {}
            }
            """,
            "Tests/ReportSecurityTests.swift"
        )
        try write(
            """
            <testsuite><testcase classname="WendyE2ETests.`report security`" name="`escapes malicious target`()" time="0.25"/></testsuite>
            """,
            first + "/test-results.xml"
        )
        try write(
            """
            # Wendy E2E test recording
            - Source: `/old/checkout/Tests/ReportSecurityTests.swift`
            - Suite: `report security`
            - Test: `escapes malicious target`
            - Function: `escapes malicious target()`

            ---

            ## Command
            - Source: `/old/checkout/Tests/ReportSecurityTests.swift:4`
            - Command: `wendy info`
            - Process ID: `123`
            """,
            recording + "/recording.md"
        )
        try write("wendy info", recording + "/recording.sh.txt")
        if !legacy {
            let metadata = E2ETestMetadata(
                schema: e2eTestMetadataSchemaID,
                sourceFilePath: "Tests/ReportSecurityTests.swift",
                sourceFileName: "ReportSecurityTests",
                suiteName: "report security",
                testName: "escapes malicious target",
                functionName: "`escapes malicious target`()",
                line: 4
            )
            try JSONEncoder().encode(metadata).write(
                to: root.appendingPathComponent(recording + "/test.json")
            )
        }
        var aggregate = try AggregateCommand.parse([
            "--package-dir", root.path, "--output-dir", root.path,
            root.appendingPathComponent(first).path,
        ])
        try aggregate.run()
        let run = root.appendingPathComponent("swift.recordings")
        let overview = try #require(try loadRunOverview(in: run))
        #expect(overview.summary.tests == 1)
        #expect(overview.summary.attemptResults == 1)
        #expect(overview.summary.passed == 1)
        #expect(overview.summary.unknown == 0)
        #expect(overview.summary.commands == 1)
        let rows = try loadRunTestAttempts(in: run).values.flatMap { $0 }
        #expect(rows.count == 1)
        #expect(rows.first?.result.artifacts.recording != nil)
        #expect(rows.first?.result.artifacts.shell != nil)
        let template = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Support/e2e-report.template.html")
        var report = try ReportCommand.parse([
            "--package-dir", root.path, "--template", template.path, "--run-dir", run.path,
        ])
        try report.run()
        let html = try String(contentsOf: run.appendingPathComponent("index.html"), encoding: .utf8)
        #expect(html.contains("data-test-status=\"pass\""))
        let links = "observations/report-security/escapes-malicious-target/\(target)/0001/"
        #expect(html.contains(links + "recording.md"))
        #expect(html.contains(links + "recording.sh.txt"))
    }

    @Test(arguments: [
        "", "- Suite: `first`\n- Suite: `second`\n- Test: `passed`\n- Function: `passed()`",
    ])
    func `unidentified legacy recordings remain unknown without guessing`(header: String) throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let observation = root.appendingPathComponent("observations/unknown/passed/local/0001")
        let attempt = root.appendingPathComponent("attempts/local/0001")
        try FileManager.default.createDirectory(at: observation, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: attempt, withIntermediateDirectories: true)
        try (header + "\n---\n\n## Command\n").write(
            to: observation.appendingPathComponent("recording.md"),
            atomically: true,
            encoding: .utf8
        )
        try """
        <testsuite><testcase classname="WendyE2ETests.first" name="passed()"/></testsuite>
        """.write(
            to: attempt.appendingPathComponent("test-results.xml"),
            atomically: true,
            encoding: .utf8
        )
        let overview = try writeRunOverview(in: root)
        #expect(overview.summary.tests == 2)
        #expect(overview.summary.passed == 1)
        #expect(overview.summary.unknown == 1)
        #expect(overview.summary.commands == 1)
    }
}
