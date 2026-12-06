import Foundation
import Testing

struct DoctorReportTests {
    private let deadline = """
        {"schema_version":1,"cli_version":"fixture","os":"linux","arch":"arm64","ok":false,
         "checks":[{"id":"diagnostics","required":true,"code":"diagnostic_timeout","status":"fail",
         "message":"Deadline expired","remediation":"Increase diagnostic timeout"}]}
        """

    @Test func requiresTypedFieldsRemediationAndDeadlineCause() throws {
        func check(_ text: String) throws {
            try DoctorPhase.deadline.check(
                text,
                version: "fixture",
                arch: "arm64",
                privateValues: ["secret-value"]
            )
        }
        try check(deadline)
        for (original, invalid) in [
            ("schema_version\":1", "schema_version\":true"),
            ("schema_version\":1", "schema_version\":1.0"),
            ("required\":true", "required\":1"),
            ("ok\":false", "ok\":true"),
            ("diagnostic_timeout", "device_unreachable"),
            ("Increase diagnostic timeout", " "),
            ("Deadline expired", #"secret\u002dvalue"#),
        ] {
            let changed = deadline.replacingOccurrences(of: original, with: invalid)
            try #require(changed != deadline)
            #expect(throws: (any Error).self) { try check(changed) }
        }
        var report = try #require(
            JSONSerialization.jsonObject(with: Data(deadline.utf8)) as? [String: Any]
        )
        let rows = try #require(report["checks"] as? [[String: Any]])
        report["checks"] = rows + rows
        #expect(throws: (any Error).self) {
            try check(
                String(decoding: JSONSerialization.data(withJSONObject: report), as: UTF8.self)
            )
        }
    }

    @Test func humanSummaryRequiresEachReadyItem() throws {
        let header = "Wendy setup\nNo blocking issues found in the checks performed.\n\nReady\n"
        let rows = [
            "Project", "Docker CLI", "Docker engine", "Docker Buildx", "Selected device",
            "Device connection", "Wendy Agent",
        ]
        func check(_ report: String) throws {
            try DoctorPhase.human.check(
                report,
                version: "fixture",
                arch: "arm64",
                privateValues: []
            )
        }
        let text = header + rows.map { "  OK  " + $0 }.joined(separator: "\n")
        try check(text)
        for altered in [
            text.replacingOccurrences(
                of: "No blocking issues found in the checks performed.",
                with: ""
            ),
            text.replacingOccurrences(of: "OK  Project", with: "FAIL  Project"),
            text + "\n  OK  Project",
        ] {
            #expect(throws: (any Error).self) { try check(altered) }
        }
    }
}
