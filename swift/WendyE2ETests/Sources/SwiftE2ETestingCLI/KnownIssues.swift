import ArgumentParser
import Foundation

/// Counts issueRecorded events, not declarations. Case numbers index Swift Testing's own
/// ordered testCases for this invocation; argument values never enter the saved artifact.
struct NativeIssueCase: Codable, Sendable {
    let suite: String
    let test: String
    let caseNumber: Int?
    var knownAssertions = 0
    var unexpectedAssertions = 0
    var otherFailures = 0
}

/// The draft PR wrote these longer keys before the reporting vocabulary was settled.
/// Only reads use the aliases. Synthesized Codable encoders always write the current keys.
func nativeResultDecoder() -> JSONDecoder {
    enum CountKey: String, CodingKey { case knownTests, knownAssertions, unexpectedAssertions }
    let decoder = JSONDecoder()
    decoder.keyDecodingStrategy = .custom { path in
        let key = path[path.count - 1]
        switch key.stringValue {
        case "knownIssueTests": return CountKey.knownTests
        case "knownIssues": return CountKey.knownAssertions
        case "unexpectedPasses": return CountKey.unexpectedAssertions
        default: return key
        }
    }
    return decoder
}

struct NativeIssues: Codable {
    static let filename = "known-issues.json"
    let cases: [NativeIssueCase]

    static func load(at attempt: URL) throws -> Self {
        let url = attempt.appendingPathComponent(filename)
        guard FileManager.default.fileExists(atPath: url.path) else { return Self(cases: []) }
        return try nativeResultDecoder().decode(Self.self, from: Data(contentsOf: url))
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
        struct Declaration {
            let name: String
            let caseIDs: [String]
        }
        var declarations: [String: Declaration] = [:]
        func consume(_ data: Data) throws {
            typealias Object = [String: Any]
            guard let record = try JSONSerialization.jsonObject(with: data) as? Object,
                record["version"] as? Int == 0,
                let payload = record["payload"] as? Object, let kind = payload["kind"] as? String
            else { throw ValidationError("Unsupported Swift Testing ABI v0 record") }
            if record["kind"] as? String == "test" {
                // Swift Testing discovers declarations before each product's runStarted.
                if ended {
                    declarations.removeAll()
                    ended = false
                    started = false
                }
                guard let id = payload["id"] as? String, let name = payload["name"] as? String,
                    kind == "suite" || kind == "function"
                else { throw ValidationError("Invalid Swift Testing declaration") }
                let cases = payload["_testCases"] as? [Object] ?? []
                let ids = try cases.map { item in
                    guard let id = item["id"] as? String else {
                        throw ValidationError("Missing native parameterized case ID")
                    }
                    return id
                }
                declarations[id] = Declaration(name: name, caseIDs: ids)
                return
            }
            guard record["kind"] as? String == "event" else {
                throw ValidationError("Unsupported Swift Testing ABI v0 record")
            }
            if kind == "runStarted" {
                guard !started || ended else { throw ValidationError("Duplicate runStarted") }
                started = true
                ended = false
            }
            guard started && !ended else {
                throw ValidationError("Missing Swift Testing runStarted")
            }
            if kind == "runEnded" { ended = true }
            guard kind == "issueRecorded" else { return }
            guard let issue = payload["issue"] as? Object, let known = issue["isKnown"] as? Bool,
                let primary = (payload["messages"] as? [Object])?.first,
                let symbol = primary["symbol"] as? String, let text = primary["text"] as? String
            else { throw ValidationError("Unsupported Swift Testing issueRecorded payload") }
            // ABI v0 encodes String(describing: issue.kind) in the primary diagnostic.
            // User comments and assertion values cannot replace that diagnostic.
            let unexpected = !known && symbol == "fail" && text == "Known issue was not recorded"
            guard let id = payload["testID"] as? String else {
                if known || unexpected { throw ValidationError("Known issue without a test ID") }
                return
            }
            guard let declaration = declarations[id] else {
                throw ValidationError("Issue for an undiscovered Swift Testing declaration")
            }
            // A function ID ends in its exact declared name followed by /filename:line:column.
            // Resolve its parent by ID, preserving punctuation inside backticked names.
            guard let location = id.lastIndex(of: "/"),
                id[..<location].hasSuffix(declaration.name)
            else {
                if !known && !unexpected { return }  // Suite-level failures remain in xUnit.
                throw ValidationError("Known issue without a Swift Testing function identity")
            }
            let prefix = id[..<location].dropLast(declaration.name.count)
            let parent = String(prefix.dropLast())
            let suiteName: String
            if prefix.last == "." {
                suiteName = parent  // Free function at module scope.
            } else if prefix.last == "/", let suiteDeclaration = declarations[parent] {
                suiteName = suiteDeclaration.name
            } else {
                throw ValidationError("Missing native parent suite for Swift Testing issue")
            }
            let suite = normalizedClassname(suiteName)
            let test = normalizedTestName(declaration.name)
            var number: Int?
            if let testCase = payload["_testCase"] as? Object {
                guard let caseID = testCase["id"] as? String,
                    let index = declaration.caseIDs.firstIndex(of: caseID)
                else {
                    throw ValidationError("Parameterized issue without a matching native case ID")
                }
                number = index + 1
            }
            let key = Key(suite: suite, test: test, number: number)
            var row = rows[key] ?? NativeIssueCase(suite: suite, test: test, caseNumber: number)
            if known {
                row.knownAssertions += 1
            } else if unexpected {
                row.unexpectedAssertions += 1
            } else if symbol == "fail" {
                row.otherFailures += 1
            } else if symbol != "warning" {
                throw ValidationError("Unsupported Swift Testing issue diagnostic symbol")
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
                return row.knownAssertions + row.unexpectedAssertions > 0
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
