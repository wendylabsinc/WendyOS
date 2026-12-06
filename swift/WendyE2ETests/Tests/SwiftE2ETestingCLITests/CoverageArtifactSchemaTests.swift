import Foundation
import JSONSchema
import Testing

/// Use the shipped documents and resolve their relative references locally.
struct CoverageArtifactSchema {
    private let schema: Schema

    init(_ name: String) throws {
        let directory = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent(
                "Support/Schemas"
            )
        func document(_ name: String) throws -> String {
            try String(
                contentsOf: directory.appendingPathComponent("wendy-e2e-\(name).schema.json"),
                encoding: .utf8
            )
        }
        let coverage = try JSONValue.parse(document("coverage"))
        let id = try #require(coverage.value(at: "/$id")?.string)
        schema = try Schema(
            instance: document(name),
            dialect: .draft2020_12,
            remoteSchemas: [id: coverage]
        )
        try #require(
            try schema.validateAgainstMetaSchema().isValid,
            "Invalid Draft 2020-12 \(name) schema"
        )
    }

    func accepts(_ instance: [String: Any]) throws -> Bool {
        let data = try JSONSerialization.data(withJSONObject: instance)
        let result = try schema.validate(instance: String(decoding: data, as: UTF8.self))
        try #require(
            result.isEvaluationComplete,
            "Incomplete schema evaluation: \(String(describing: result.evaluationErrors))"
        )
        return result.isValid
    }

    func check(file: URL) throws {
        let result = try schema.validate(instance: String(contentsOf: file, encoding: .utf8))
        #expect(
            result.isValid,
            "Schema mismatch in \(file.lastPathComponent): \(String(describing: result.errors))"
        )
    }
}

@Suite
struct CoverageArtifactSchemaTests {
    private let sourceID = String(repeating: "a", count: 64)
    private let revision = String(repeating: "b", count: 40)

    @Test func `attempt allows an optional boolean coverage request`() throws {
        let schema = try CoverageArtifactSchema("attempt")
        func nullFields(_ keys: [String]) -> [String: Any] {
            Dictionary(uniqueKeysWithValues: keys.map { ($0, NSNull()) })
        }
        var attempt: [String: Any] = [
            "kind": "wendy-e2e-attempt", "version": 1, "attemptID": "local.0001",
            "createdAt": "2026-11-25T10:00:00Z", "exitStatus": 0,
            "git": [
                "commit": NSNull(), "branch": NSNull(), "ref": NSNull(), "remote": NSNull(),
                "dirty": false,
            ] as [String: Any],
            "github": nullFields([
                "repository", "workflow", "runID", "runAttempt", "job", "actor", "sha",
            ]),
            "target": nullFields([
                "cliOS", "cliAddress", "cliUser", "agentOS", "agentAddress", "agentUser",
                "transport",
            ]),
            "paths": [
                "attemptDirectory": "attempt", "outputDirectory": "output",
                "cliRunDirectory": "cli",
                "cliBinDirectory": "cli/bin", "agentRunDirectory": "agent",
                "agentBinDirectory": NSNull(),
            ] as [String: Any],
            "test": ["filters": [], "isolation": "per-test", "parallel": false] as [String: Any],
            "tools": nullFields(["swift", "go", "wendy", "wendyPath"]),
        ]
        #expect(try schema.accepts(attempt))
        for value in [true, false] {
            attempt["coverageRequested"] = value
            #expect(try schema.accepts(attempt))
        }
        for value in ["true", "false", 1, 0, NSNull()] as [Any] {
            attempt["coverageRequested"] = value
            #expect(try !schema.accepts(attempt), "Invalid coverageRequested: \(value)")
        }
        attempt.removeValue(forKey: "coverageRequested")
        attempt["unexpected"] = true
        #expect(try !schema.accepts(attempt))
        attempt.removeValue(forKey: "unexpected")
        var coverage: [String: Any] = [
            "status": "captured", "sourceID": sourceID, "agent": "managed", "errors": [],
        ]
        attempt["coverage"] = coverage
        #expect(try schema.accepts(attempt))
        coverage["sourceID"] = "invalid"
        attempt["coverage"] = coverage
        #expect(try !schema.accepts(attempt))
    }

    @Test func `source permits legacy capture omission and enforces each capture state`() throws {
        let schema = try CoverageArtifactSchema("coverage")
        var source: [String: Any] = [
            "sourceID": sourceID, "revision": revision, "counterMode": "atomic",
            "goVersion": "go1.27.4", "agent": "managed", "scope": "linked Go",
            "nonGo": "excluded", "files": [:], "packages": [:],
        ]
        #expect(try schema.accepts(source))
        let incomplete = [
            "status": "incomplete", "error": "suite interrupted", "unexecuted": "unknown",
        ]
        for capture: [String: Any] in [
            ["status": "running"], ["status": "completed", "cases": 1009], incomplete,
        ] {
            source["capture"] = capture
            #expect(try schema.accepts(source))
        }
        let invalid: [Any] = [
            NSNull(), [:], ["status": "unknown"], ["status": "running", "cases": 1],
            ["status": "completed"], ["status": "completed", "cases": -1],
            ["status": "completed", "cases": true],
            ["status": "incomplete", "error": "stopped"],
            ["status": "incomplete", "error": 1, "unexecuted": "unknown"],
            ["status": "incomplete", "error": "stopped", "unexecuted": false],
            [
                "status": "incomplete", "error": "stopped", "unexecuted": "unknown",
                "unexpected": true,
            ],
        ]
        for capture in invalid {
            source["capture"] = capture
            #expect(try !schema.accepts(source), "Invalid capture: \(capture)")
        }
    }

    @Test func `run attempts require complete provenance for measured statuses`() throws {
        let schema = try CoverageArtifactSchema("coverage")
        for status in ["collected", "captured", "no-data", "incomplete", "not-collected"] {
            let cases: [([String: String], Bool)] = [
                (["sourceID": sourceID, "revision": revision], true),
                ([:], ["incomplete", "not-collected"].contains(status)),
                (["sourceID": sourceID], false), (["revision": revision], false),
                (["sourceID": sourceID, "revision": "invalid"], false),
            ]
            for (fields, valid) in cases {
                var attempt = fields
                attempt["attempt"] = "local.0001"
                attempt["status"] = status
                let run: [String: Any] = [
                    "status": "incomplete", "attempts": [attempt], "errors": [],
                ]
                #expect(try schema.accepts(run) == valid, "\(attempt)")
            }
        }
    }

    @Test func `compared specs allow older records and reject malformed comparison fields`() throws
    {
        let schema = try CoverageArtifactSchema("diff")
        var compared: [String: Any] = [
            "status": "compared", "baseRevision": revision, "sourceRevision": revision,
            "range": "base..head", "specs": [],
        ]
        let cases: [([String: Any], Bool)] = [
            ([:], true), (["specsStatus": "compared"], true),
            (["specsStatus": "unavailable", "specsReason": "Ambiguous spec identity"], true),
            (["specsStatus": "unknown"], false),
            (["specsStatus": "unavailable", "specsReason": 42], false),
            (["unexpected": true], false),
        ]
        for (fields, valid) in cases {
            #expect(
                try schema.accepts(compared.merging(fields) { _, rhs in rhs }) == valid,
                "\(fields)"
            )
        }
        compared["sourceRevision"] = nil
        compared["specsStatus"] = "compared"
        #expect(try !schema.accepts(compared))
    }
}
