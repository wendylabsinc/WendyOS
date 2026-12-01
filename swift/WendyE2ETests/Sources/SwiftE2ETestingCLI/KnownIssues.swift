import ArgumentParser
import Foundation

/// Counts issueRecorded events, not declarations. Case numbers index Swift Testing's own
/// ordered testCases for this invocation; argument values never enter the saved artifact.
struct NativeIssueCase: Codable, Sendable {
    let suite: String
    let test: String
    let caseNumber: Int?
    var knownIssues = 0
    var unexpectedPasses = 0
    var otherFailures = 0
}

struct NativeIssues: Codable {
    static let filename = "known-issues.json"
    let cases: [NativeIssueCase]

    static func load(at attempt: URL) throws -> Self {
        let url = attempt.appendingPathComponent(filename)
        guard FileManager.default.fileExists(atPath: url.path) else { return Self(cases: []) }
        return try JSONDecoder().decode(Self.self, from: Data(contentsOf: url))
    }

    func cases(suite: String, test: String) -> [NativeIssueCase] {
        cases.filter { $0.suite == suite && $0.test == test }
    }

    static func read(stream: URL) throws -> Self {
        let file = try FileHandle(forReadingFrom: stream)
        defer { try? file.close() }
        var pending = Data()
        var started = false
        var ended = false
        struct Key: Hashable {
            var suite: String
            var test: String
            var number: Int?
        }
        var rows: [Key: NativeIssueCase] = [:]
        func consume(_ data: Data) throws {
            typealias Object = [String: Any]
            guard let record = try JSONSerialization.jsonObject(with: data) as? Object,
                let event = record["event"] as? Object, let kind = event["kind"] as? Object,
                kind.count == 1
            else { throw ValidationError("Unsupported Swift Testing snapshot event") }
            if kind["runStarted"] != nil {
                guard !started || ended else { throw ValidationError("Duplicate runStarted") }
                started = true
                ended = false
            }
            guard started && !ended else {
                throw ValidationError("Missing Swift Testing runStarted")
            }
            if kind["runEnded"] != nil { ended = true }
            guard let recorded = kind["issueRecorded"] as? Object else { return }
            guard let issue = recorded["_0"] as? Object, let known = issue["isKnown"] as? Bool,
                let issueKind = issue["kind"] as? Object, issueKind.count == 1
            else { throw ValidationError("Unsupported Swift Testing issueRecorded payload") }
            let unexpected = issueKind["knownIssueNotRecorded"] as? Bool == true
            guard let identity = event["testID"] as? Object,
                let components = identity["nameComponents"] as? [String],
                let name = components.last, let module = identity["moduleName"] as? String
            else {
                if known || unexpected {
                    throw ValidationError("Known issue without a test identity")
                }
                return  // Process-level failures remain the runner's responsibility.
            }
            var number: Int?
            if let context = record["eventContext"] as? Object,
                let testCase = context["testCase"] as? Object,
                let arguments = testCase["arguments"] as? [Object], !arguments.isEmpty
            {
                guard let id = testCase["id"] as? NSDictionary,
                    let test = context["test"] as? Object,
                    let cases = test["testCases"] as? [Object],
                    let index = cases.firstIndex(where: { ($0["id"] as? NSDictionary) == id })
                else {
                    throw ValidationError("Parameterized issue without a matching native case ID")
                }
                number = index + 1
            }
            let suite = normalizedClassname(components.dropLast().last ?? module)
            let test = normalizedTestName(name)
            let key = Key(suite: suite, test: test, number: number)
            var row = rows[key] ?? NativeIssueCase(suite: suite, test: test, caseNumber: number)
            if known {
                row.knownIssues += 1
            } else if unexpected {
                row.unexpectedPasses += 1
            } else if (issue["severity"] as? Object)?["warning"] == nil {
                row.otherFailures += 1
            }
            rows[key] = row
        }
        while let block = try file.read(upToCount: 65536), !block.isEmpty {
            pending.append(block)
            while let end = pending.firstIndex(of: 10) {
                try consume(pending[..<end])
                pending = pending.suffix(from: end + 1)
            }
        }
        if !pending.isEmpty { try consume(pending) }
        guard ended else {
            throw ValidationError("Incomplete Swift Testing event capture (missing runEnded)")
        }
        let marked = Set(
            rows.keys.filter { key in
                guard let row = rows[key] else { return false }
                return row.knownIssues + row.unexpectedPasses > 0
            }.map { Key(suite: $0.suite, test: $0.test, number: nil) }
        )
        let cases = rows.values.filter {
            marked.contains(Key(suite: $0.suite, test: $0.test, number: nil))
        }
        return Self(
            cases: cases.sorted {
                ($0.suite, $0.test, $0.caseNumber ?? 0) < ($1.suite, $1.test, $1.caseNumber ?? 0)
            }
        )
    }
}

struct CaptureIssuesCommand: ParsableCommand {
    static let configuration = CommandConfiguration(commandName: "_issues", shouldDisplay: false)
    @Argument var stream: String
    @Argument var attempt: String

    mutating func run() throws {
        let issues = try NativeIssues.read(stream: URL(fileURLWithPath: stream))
        let output = URL(fileURLWithPath: attempt).appendingPathComponent(NativeIssues.filename)
        try JSONEncoder().encode(issues).write(to: output, options: .atomic)
    }
}

struct NativeIssueAttempt: Codable, Sendable {
    let target: String
    let attempt: String
    let cases: [NativeIssueCase]

    static func load(run: URL) throws -> [Self] {
        let attempts = try runAttemptArtifactURLsByTarget(in: run)
        return try attempts.keys.sorted().flatMap { target in
            try attempts[target, default: []].compactMap { url -> Self? in
                let rows = try NativeIssues.load(at: url).cases
                return rows.isEmpty
                    ? nil : Self(target: target, attempt: url.lastPathComponent, cases: rows)
            }
        }
    }
}
