import ArgumentParser
import Foundation

#if canImport(FoundationXML)
    import FoundationXML
#endif

/// Only the mixed-scope passing view uses issue eligibility. The ordinary aggregate includes all validated natives.
private struct PassingIssueRecord: Decodable {
    let passingOnlyEligible: Bool
    let knownIssues: Int
    let unexpectedPasses: Int

    static func cleanCases(
        in input: URL,
        attempt: [String: Any],
        records: [[String: Any]]
    ) -> Set<String>? {
        let sidecar = input.appendingPathComponent(CoverageIssueSidecar.filename)
        let hasSidecar = CoverageIO.exists(sidecar)
        let issueAware =
            hasSidecar || attempt["nativeIssuesRequested"] != nil
            || records.contains {
                $0["passingOnlyEligible"] != nil || $0["knownIssues"] != nil
                    || $0["unexpectedPasses"] != nil
            }
        // Historical captures predate all three issue artifacts. Their exit/status checks are applied below.
        guard issueAware else { return nil }
        guard hasSidecar, let issues = try? CoverageIssueSidecar.load(at: input),
            let data = try? Data(contentsOf: input.appendingPathComponent("test-results.xml"))
        else { return [] }
        let parser = XMLParser(data: data)
        guard parser.parse(), parser.parserError == nil,
            let xml = try? XMLDocument(data: data, options: [.nodeLoadExternalEntitiesNever]),
            let cases = try? xml.nodes(forXPath: "//testcase")
        else { return [] }

        var excluded = Set(issues.cases.map { $0.suite + "/" + $0.test + "()" })
        var seen = Set<String>()
        for case let test as XMLElement in cases {
            guard let suite = test.attribute(forName: "classname")?.stringValue,
                let name = test.attribute(forName: "name")?.stringValue
            else { return [] }
            let key = normalizedClassname(suite) + "/" + normalizedTestName(name) + "()"
            if !seen.insert(key).inserted
                || ["failure", "error", "skipped"].contains(where: {
                    !test.elements(forName: $0).isEmpty
                })
            {
                excluded.insert(key)
            }
        }
        return seen.subtracting(excluded)
    }

    static func admits(_ record: [String: Any], cleanCases: Set<String>?) -> Bool {
        guard let cleanCases else { return true }  // Legacy journal.
        guard let key = record["test"] as? String, cleanCases.contains(key),
            let data = try? JSONSerialization.data(withJSONObject: record),
            let row = try? JSONDecoder().decode(Self.self, from: data)
        else { return false }
        return row.passingOnlyEligible && row.knownIssues == 0 && row.unexpectedPasses == 0
    }
}

/// Native files are only unpacked into scratch space. Reaggregation can change
/// the comparison base without executing tests or expanding delivered evidence.
struct AggregateCoverageAttempt {
    let input: URL
    let scratch: URL
    let source: [String: Any]
    let result: [String: Any]
    let natives: [URL]
    let passingNatives: [URL]

    init(input: URL, repo: URL) throws {
        self.input = input
        let workspace = try CoverageIO.temporaryDirectory()
        scratch = workspace
        do {
            for name in [
                "coverage/source.json", "coverage/tests.json", "attempt.json", "timeout.json",
            ] {
                let original = input.appendingPathComponent(name)
                if CoverageIO.exists(original) {
                    let destination = workspace.appendingPathComponent(name)
                    try FileManager.default.createDirectory(
                        at: destination.deletingLastPathComponent(),
                        withIntermediateDirectories: true
                    )
                    try FileManager.default.copyItem(at: original, to: destination)
                }
            }
            let archive = input.appendingPathComponent("coverage/go-native.tar.gz")
            if CoverageIO.exists(archive) {
                _ = try GoCoverage.unpackNativeArchive(run: input, into: workspace)
            } else {
                for original in try GoCoverage.nativeFiles(run: input) {
                    let destination = workspace.appendingPathComponent(
                        try CoverageIO.relative(original, to: input)
                    )
                    try FileManager.default.createDirectory(
                        at: destination.deletingLastPathComponent(),
                        withIntermediateDirectories: true
                    )
                    try FileManager.default.copyItem(at: original, to: destination)
                }
            }
            let records = try CoverageIO.records(
                workspace.appendingPathComponent("coverage/tests.json")
            )
            for record in records {
                if let directory = record["directory"] as? String {
                    let original = try CoverageIO.evidence(directory + "/test.json", in: input)
                    if CoverageIO.exists(original) {
                        let destination = try CoverageIO.evidence(
                            directory + "/test.json",
                            in: workspace
                        )
                        try FileManager.default.createDirectory(
                            at: destination.deletingLastPathComponent(),
                            withIntermediateDirectories: true
                        )
                        try FileManager.default.copyItem(at: original, to: destination)
                    }
                }
            }
            let provenance = try CoverageIO.read(
                workspace.appendingPathComponent("coverage/source.json")
            )
            try GoCoverage.validateSource(provenance)
            let info = try CoverageIO.read(workspace.appendingPathComponent("attempt.json"))
            guard
                (info["git"] as? [String: Any])?["commit"] as? String == provenance["revision"]
                    as? String
            else { throw ValidationError("Attempt revision differs from coverage build") }
            _ = try GoCoverage(repo: repo, run: workspace).deriveAttempt()
            source = provenance
            result = try CoverageIO.read(workspace.appendingPathComponent("coverage/summary.json"))
            let derived = result["tests"] as! [[String: Any]]
            let cleanCases = PassingIssueRecord.cleanCases(
                in: input,
                attempt: info,
                records: records
            )
            var natives: [URL] = []
            var passing: [URL] = []
            for record in derived {
                guard let directory = record["directory"] as? String else { continue }
                let metadata = try CoverageIO.evidence(directory + "/test.json", in: workspace)
                if CoverageIO.exists(metadata) {
                    let info = try CoverageIO.read(metadata)
                    if record["nativeValidated"] as? Bool == true {
                        let native = try CoverageIO.evidence(
                            directory + "/coverage/go",
                            in: workspace
                        )
                        natives.append(native)
                        if record["status"] as? String == "collected",
                            record["testExitStatus"] as? Int == 0,
                            PassingIssueRecord.admits(record, cleanCases: cleanCases)
                        {
                            passing.append(native)
                        }
                    }
                    try CoverageIO.write(
                        info,
                        to: try CoverageIO.evidence(directory + "/test.json", in: input)
                    )
                }
            }
            self.natives = natives
            passingNatives = passing
            for name in ["coverage/summary.json", "attempt.json"] {
                try CoverageIO.write(
                    try JSONSerialization.jsonObject(
                        with: Data(contentsOf: workspace.appendingPathComponent(name))
                    ),
                    to: input.appendingPathComponent(name)
                )
            }
        } catch {
            try? FileManager.default.removeItem(at: workspace)
            throw error
        }
    }
}

/// A run and its targets share Git work and diagnostics, but score their own profiles.
struct RunCoverageAggregation {
    let run: URL
    private let repo: URL?
    let diff: String?
    private var comparisons: [String: Result<E2EGitComparison, any Error>] = [:]
    private var diagnostics = Set<String>()

    init(run: URL, repo: URL?, diff: String?) {
        self.run = run
        self.repo = repo
        self.diff = diff
    }

    fileprivate mutating func comparison(inputs: [URL], range: String) throws -> E2EGitComparison {
        guard let repo else {
            throw ValidationError("Comparison needs the matching source repository")
        }
        let revisions = try Set(
            inputs.compactMap { input in
                CoverageIO.recordedRevision(
                    try CoverageIO.read(input.appendingPathComponent("attempt.json"))
                )
            }
        )
        guard revisions.count == 1, let revision = revisions.first else {
            throw ValidationError("Comparison needs one immutable tested revision")
        }
        if let cached = comparisons[revision] { return try cached.get() }
        let result = Result {
            try E2EGitComparison(repo: repo, range: range, testedRevision: revision)
        }
        comparisons[revision] = result
        return try result.get()
    }

    fileprivate mutating func logOnce(_ message: String) {
        if diagnostics.insert(message).inserted {
            FileHandle.standardError.write(Data((message + "\n").utf8))
        }
    }
}

private func linkedScope(_ source: [String: Any]) throws -> Data {
    try JSONSerialization.data(
        withJSONObject: [
            "files": source["files"]!, "packages": source["packages"]!,
            "counterMode": source["counterMode"]!,
        ],
        options: [.sortedKeys]
    )
}

func aggregateGoCoverage(
    inputs: [URL],
    captured: [AggregateCoverageAttempt],
    errors initialErrors: [String],
    context: inout RunCoverageAggregation,
    target: String? = nil
) throws -> Bool {
    let run = context.run
    let diff = context.diff
    let coverage = run.appendingPathComponent("coverage")
    let destination =
        try target.map { try CoverageIO.evidence("targets/" + $0, in: coverage) } ?? coverage
    if target == nil {
        try CoverageIO.remove(run.appendingPathComponent("comparison.json"))
        try CoverageIO.remove(run.appendingPathComponent("diff.json"))
    }
    // Never reuse a profile/totals left by another set of attempts.
    try CoverageIO.remove(destination)
    var errors = initialErrors
    var result: [String: Any] = ["status": "not-collected", "errors": errors]
    var mixed = try target == nil && Set(captured.map { try linkedScope($0.source) }).count > 1
    // A rejected input may be the only full reference. Keep its failure from
    // turning the remaining CLI profile into a smaller run-level denominator.
    if target == nil, !initialErrors.isEmpty, captured.count < inputs.count {
        let roles = inputs.compactMap { input -> Set<String>? in
            let manifest = input.appendingPathComponent("coverage/source.json")
            if let source = try? CoverageIO.read(manifest),
                let packages = source["packages"] as? [String: [String]]
            {
                return Set(packages.keys)
            }
            guard let attempt = try? CoverageIO.read(input.appendingPathComponent("attempt.json")),
                attempt["coverageRequested"] as? Bool == true,
                let test = attempt["test"] as? [String: Any],
                let managed = test["managedAgent"] as? Bool
            else { return nil }
            return managed ? ["wendy", "wendy-agent"] : ["wendy"]
        }
        mixed = mixed || (roles.contains(["wendy"]) && roles.contains(["wendy", "wendy-agent"]))
    }
    var first = captured.first
    if mixed {
        first =
            captured.filter { CLIOnlyCoverage.isFull($0.source) && !$0.passingNatives.isEmpty }
            .min { $0.input.path < $1.input.path } ?? first
    }
    var compatible = !mixed || initialErrors.isEmpty
    if let first {
        let identity = first.source["sourceID"] as? String
        let revision = first.source["revision"] as? String
        let expectedScope = try linkedScope(first.source)
        for attempt in captured {
            if try attempt.source["sourceID"] as? String != identity
                || attempt.source["revision"] as? String != revision
                || (!mixed && (try linkedScope(attempt.source)) != expectedScope)
            {
                compatible = false
                errors.append(
                    "Incompatible coverage source revision or build scope: "
                        + attempt.input.lastPathComponent
                )
            }
            errors += attempt.result["errors"] as? [String] ?? []
        }
        result["sourceID"] = identity
        result["sourceRevision"] = revision
        result["scope"] = first.source["scope"]
        let natives = captured.flatMap(\.natives)
        if compatible && (mixed || !natives.isEmpty) {
            do {
                if mixed {
                    result["summary"] = try CLIOnlyCoverage.profile(
                        captured,
                        reference: first,
                        destination: destination
                    )
                    for attempt in captured
                    where (attempt.result["errors"] as? [String])?.isEmpty == true
                        && (attempt.result["tests"] as? [[String: Any]])?.contains(where: {
                            $0["nativeValidated"] as? Bool == true
                                && ($0["status"] as? String != "collected"
                                    || $0["testExitStatus"] as? Int != 0)
                        }) == true
                    {
                        errors.append(
                            "Coverage interval without a passing exit: "
                                + attempt.input.lastPathComponent
                        )
                    }
                } else if captured.count == 1, let summary = first.result["summary"] {
                    try FileManager.default.createDirectory(
                        at: destination,
                        withIntermediateDirectories: true
                    )
                    try FileManager.default.copyItem(
                        at: first.scratch.appendingPathComponent("coverage/coverage.out"),
                        to: destination.appendingPathComponent("coverage.out")
                    )
                    result["summary"] = summary
                } else {
                    result["summary"] = try GoCoverage.profile(
                        natives,
                        destination: destination,
                        source: first.source
                    )
                }
            } catch {
                if mixed { compatible = false }
                errors.append(String(describing: error))
            }
        }
        let statements = (result["summary"] as? [String: Any])?["statements"] as? Int ?? 0
        result["status"] =
            errors.isEmpty ? (statements == 0 ? "no-data" : "collected") : "incomplete"
    } else if !errors.isEmpty {
        result["status"] = "incomplete"
    }
    result["attempts"] = try inputs.map { input -> [String: Any] in
        if let attempt = captured.first(where: { $0.input == input }) {
            return [
                "attempt": input.lastPathComponent, "sourceID": attempt.source["sourceID"]!,
                "revision": attempt.source["revision"]!, "status": attempt.result["status"]!,
            ]
        }
        return [
            "attempt": input.lastPathComponent,
            "status": try GoCoverage.wasRequested(run: input) ? "incomplete" : "not-collected",
        ]
    }
    result["errors"] = errors
    if let diff {
        var comparison = E2ERunComparison(status: "unavailable", range: diff)
        do {
            let git = try context.comparison(inputs: inputs, range: diff)
            comparison.status = "compared"
            comparison.baseRevision = git.base
            comparison.sourceRevision = git.head
            if target == nil {
                do {
                    comparison.specs = try git.specs()
                    comparison.specsStatus = "compared"
                } catch {
                    comparison.specsStatus = "unavailable"
                    comparison.specsReason = String(describing: error)
                    context.logOnce("WARNING: E2E aggregate spec comparison unavailable: \(error)")
                }
            }
            do {
                if let first {
                    guard compatible, first.source["revision"] as? String == git.head else {
                        throw ValidationError("Comparison source differs from measured build")
                    }
                    comparison.sourceID = first.source["sourceID"] as? String
                    let profile = destination.appendingPathComponent("coverage.out")
                    if CoverageIO.exists(profile) {
                        comparison.profileSHA256 = try CoverageIO.sha256(file: profile)
                    }
                    var changed = try git.goCoverage(
                        source: first.source,
                        profile: profile,
                        complete: errors.isEmpty && CoverageIO.exists(profile)
                    )
                    changed["provenance"] = [
                        "baseRevision": git.base, "sourceRevision": git.head,
                        "sourceID": comparison.sourceID ?? "",
                        "profileSHA256": comparison.profileSHA256.map { $0 as Any } ?? NSNull(),
                    ]
                    result["diff"] = changed
                } else {
                    result["diff"] = [
                        "status": "unavailable", "reason": "Go coverage not captured",
                        "percent": NSNull(),
                    ]
                }
            } catch {
                result["diff"] = [
                    "status": "unavailable", "reason": String(describing: error),
                    "percent": NSNull(),
                ]
            }
        } catch {
            comparison.status = "unavailable"
            comparison.reason = String(describing: error)
            comparison.specs = []
            result["diff"] = [
                "status": "unavailable", "reason": String(describing: error), "percent": NSNull(),
            ]
        }
        if let detail = result["diff"] as? [String: Any],
            detail["status"] as? String == "unavailable"
        {
            let reason = detail["reason"] as? String ?? "No comparison result"
            context.logOnce("WARNING: E2E aggregate comparison unavailable: \(reason)")
        }
        if target == nil {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
            try encoder.encode(comparison).write(
                to: run.appendingPathComponent("diff.json"),
                options: .atomic
            )
        }
    }
    if !captured.isEmpty || !errors.isEmpty || diff != nil {
        try CoverageIO.write(result, to: destination.appendingPathComponent("summary.json"))
    }
    for error in errors {
        context.logOnce("ERROR: E2E aggregate coverage: \(error)")
    }
    return !errors.isEmpty
}
