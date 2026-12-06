import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct WorkflowGateTests {
    private let product = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .deletingLastPathComponent().deletingLastPathComponent()

    private var workflowURL: URL {
        product.appendingPathComponent(".github/workflows/swift-e2e-tests.yml")
    }
    private var actionURL: URL {
        product.appendingPathComponent(".github/actions/swift-e2e-run/action.yml")
    }

    private func text(at url: URL) throws -> String {
        try String(contentsOf: url, encoding: .utf8)
    }

    private func jobCondition(_ job: String, in source: String) throws -> String {
        let lines = source.components(separatedBy: .newlines)
        guard let start = lines.firstIndex(of: "  \(job):") else {
            throw GateError.missing("job \(job)")
        }
        guard let condition = lines[(start + 1)...].firstIndex(of: "    if: >-") else {
            throw GateError.missing("condition for \(job)")
        }
        let body = lines[(condition + 1)...].prefix { $0.hasPrefix("      ") }
        return body.joined(separator: " ").replacingOccurrences(of: "${{", with: "")
            .replacingOccurrences(of: "}}", with: "").trimmingCharacters(
                in: .whitespacesAndNewlines
            )
    }

    private func workflowSection(_ name: String, in source: String) throws -> String {
        let lines = source.components(separatedBy: .newlines)
        guard let start = lines.firstIndex(of: "  \(name):") else {
            throw GateError.missing("workflow section \(name)")
        }
        let end =
            lines[(start + 1)...].firstIndex(where: {
                $0.range(of: #"^  [A-Za-z0-9_-]+:$"#, options: .regularExpression) != nil
            }) ?? lines.endIndex
        return lines[start..<end].joined(separator: "\n")
    }

    private func jobBlock(_ job: String, in source: String) throws -> String {
        let lines = source.components(separatedBy: .newlines)
        guard let start = lines.firstIndex(of: "  \(job):") else {
            throw GateError.missing("job \(job)")
        }
        let end =
            lines[(start + 1)...].firstIndex(where: {
                $0.range(of: #"^  [A-Za-z0-9_-]+:$"#, options: .regularExpression) != nil
            }) ?? lines.endIndex
        return lines[start..<end].joined(separator: "\n")
    }

    private func step(named name: String, indent: Int, in source: String) throws -> String {
        let pad = String(repeating: " ", count: indent)
        let lines = source.components(separatedBy: .newlines)
        guard let start = lines.firstIndex(of: "\(pad)- name: \(name)") else {
            throw GateError.missing("step \(name)")
        }
        let end =
            lines[(start + 1)...].firstIndex(where: { $0.hasPrefix("\(pad)- name: ") })
            ?? lines.endIndex
        return lines[start..<end].joined(separator: "\n")
    }

    private func step(containing marker: String, indent: Int, in source: String) throws -> String {
        let pad = String(repeating: " ", count: indent)
        let lines = source.components(separatedBy: .newlines)
        guard let start = lines.firstIndex(where: { $0 == "\(pad)- uses: \(marker)" }) else {
            throw GateError.missing("step using \(marker)")
        }
        let end =
            lines[(start + 1)...].firstIndex(where: { $0.hasPrefix("\(pad)- ") }) ?? lines.endIndex
        return lines[start..<end].joined(separator: "\n")
    }

    private func shellBody(of step: String, indent: Int) throws -> String {
        let pad = String(repeating: " ", count: indent)
        let lines = step.components(separatedBy: .newlines)
        guard let run = lines.firstIndex(of: "\(pad)run: |") else {
            throw GateError.missing("literal run block")
        }
        let bodyIndent = pad + "  "
        return lines[(run + 1)...].prefix { $0.isEmpty || $0.hasPrefix(bodyIndent) }
            .map { $0.isEmpty ? "" : String($0.dropFirst(bodyIndent.count)) }
            .joined(separator: "\n")
    }

    private func evaluate(
        _ condition: String,
        results: [String],
        attempt: String,
        event: String,
        runCancelled: Bool = false,
        quiet: Bool = false,
        workflow: String = "Swift E2E Tests"
    ) throws -> Bool {
        var expression = try GateExpression(
            condition,
            values: [
                "needs.*.result": .strings(results),
                "github.run_attempt": .string(attempt),
                "github.event_name": .string(event),
                "github.workflow": .string(workflow),
                "inputs.quiet": .boolean(quiet),
                "run_cancelled": .boolean(runCancelled),
            ]
        )
        return try expression.evaluate()
    }

    private func started(
        _ results: [String],
        attempt: String = "1",
        event: String = "pull_request",
        runCancelled: Bool = false
    ) throws -> (Bool, Bool) {
        let source = try text(at: workflowURL)
        return (
            try evaluate(
                jobCondition("swift-e2e-analyze", in: source),
                results: results,
                attempt: attempt,
                event: event,
                runCancelled: runCancelled
            ),
            try evaluate(
                jobCondition("swift-e2e-passed", in: source),
                results: results,
                attempt: attempt,
                event: event,
                runCancelled: runCancelled
            )
        )
    }

    @Test
    func `named run shapes choose analysis or pass recording`() throws {
        let cases: [(String, [String], String, String, (Bool, Bool))] = [
            ("failure on a PR", ["skipped", "failure"], "1", "pull_request", (true, false)),
            ("failure on main", ["skipped", "failure"], "1", "push", (true, false)),
            ("failure beside success", ["success", "failure"], "1", "push", (true, false)),
            ("job cancelled, run not", ["skipped", "cancelled"], "1", "push", (true, false)),
            (
                "job cancelled beside success", ["cancelled", "success"], "1", "pull_request",
                (true, false)
            ),
            (
                "green first attempt on a PR", ["skipped", "success"], "1", "pull_request",
                (false, true)
            ),
            ("green first attempt on main", ["skipped", "success"], "1", "push", (false, true)),
            (
                "green second attempt on a PR", ["skipped", "success"], "2", "pull_request",
                (true, false)
            ),
            ("green second attempt on main", ["skipped", "success"], "2", "push", (true, false)),
            ("green dispatch", ["skipped", "success"], "1", "workflow_dispatch", (true, false)),
            ("failed dispatch", ["skipped", "failure"], "1", "workflow_dispatch", (true, false)),
            ("green reusable caller", ["skipped", "success"], "1", "workflow_call", (false, true)),
            (
                "failed reusable caller", ["skipped", "failure"], "1", "workflow_call",
                (true, false)
            ),
            ("all skipped on a PR", ["skipped", "skipped"], "1", "pull_request", (false, false)),
            ("all skipped on main", ["skipped", "skipped"], "1", "push", (false, false)),
            (
                "all skipped dispatch", ["skipped", "skipped"], "1", "workflow_dispatch",
                (true, false)
            ),
            ("all skipped rerun", ["skipped", "skipped"], "2", "push", (true, false)),
        ]
        for (name, results, attempt, event, expected) in cases {
            let actual = try started(results, attempt: attempt, event: event)
            #expect(actual.0 == expected.0, "\(name): analyze")
            #expect(actual.1 == expected.1, "\(name): passed")
        }
    }

    @Test
    func `cancelled runs start neither follow-up`() throws {
        for results in [
            ["skipped", "cancelled"], ["skipped", "failure"], ["skipped", "success"],
        ] {
            let actual = try started(results, runCancelled: true)
            #expect(actual == (false, false))
        }
    }

    @Test
    func `quiet diagnostics never run analysis or notifications`() throws {
        let outcomes = ["success", "failure", "cancelled", "skipped"]
        for first in outcomes {
            for second in outcomes {
                for attempt in ["1", "2"] {
                    for event in ["workflow_dispatch", "workflow_call", "push"] {
                        for condition in ["swift-e2e-analyze", "swift-e2e-passed"] {
                            let source = try text(at: workflowURL)
                            #expect(
                                try evaluate(
                                    jobCondition(condition, in: source),
                                    results: [first, second],
                                    attempt: attempt,
                                    event: event,
                                    quiet: true
                                ) == false
                            )
                        }
                    }
                }
            }
        }
    }

    @Test
    func `coverage runs only on direct nightly and manual runs`() throws {
        let workflow = try text(at: workflowURL)
        #expect(workflow.contains("  schedule:\n    - cron: '17 3 * * *'"))
        let ubuntu = try jobBlock("swift-e2e-local-ubuntu", in: workflow)
        let runAction = try step(
            containing: "./.github/actions/swift-e2e-run",
            indent: 6,
            in: ubuntu
        )
        let expression = try #require(
            runAction.components(separatedBy: "coverage:").dropFirst().first?
                .components(separatedBy: "\n").first?.trimmingCharacters(in: .whitespaces)
        )
        #expect(expression.hasPrefix("${{") && expression.hasSuffix("}}"))
        let condition = expression.replacingOccurrences(of: "${{", with: "")
            .replacingOccurrences(of: "}}", with: "").trimmingCharacters(in: .whitespaces)
        let build = try text(
            at: workflowURL.deletingLastPathComponent().appendingPathComponent("build.yml")
        )
        for caller in ["Swift E2E Tests", "Build products and release"] {
            for event in ["schedule", "workflow_dispatch", "push", "pull_request", "workflow_call"]
            {
                for quiet in [false, true] {
                    let expected =
                        caller == "Swift E2E Tests"
                        && ["schedule", "workflow_dispatch"].contains(event)
                    #expect(
                        try evaluate(
                            condition,
                            results: [],
                            attempt: "1",
                            event: event,
                            quiet: quiet,
                            workflow: caller
                        ) == expected
                    )
                }
            }
        }
        #expect(!workflow.contains("inputs.coverage"))
        #expect(workflow.range(of: #"(?m)^      coverage:"#, options: .regularExpression) == nil)
        let defaults = workflow.components(separatedBy: "        default: false").count - 1
        #expect(defaults == 2)
        let ubuntuPrefix = workflow.components(separatedBy: "  swift-e2e-local-ubuntu:").first ?? ""
        #expect(ubuntuPrefix.contains("    if: false"))
        #expect(build.contains("uses: ./.github/workflows/swift-e2e-tests.yml"))
        #expect(!build.contains("quiet:"))
    }

    @Test
    func `CLI workflow triggers on its actual dependencies`() throws {
        let cli = try text(
            at: product.appendingPathComponent(".github/workflows/swift-e2e-cli-tests.yml")
        )
        let dependencies = [
            ".github/workflows/build.yml", ".github/actions/swift-e2e-run/action.yml",
            "swift/Scripts/E2EAggregate.sh", "swift/Scripts/E2ETest.sh",
            "swift/Scripts/E2EReview.sh",
            "swift/Scripts/E2EReport.sh", "go/cmd/wendy/coverage_e2e.go",
            "go/cmd/wendy-agent/coverage_e2e.go", "go.mod", "go.sum",
            "swift/WendyE2ETests/Tests/WendyE2ETests/ContextCLIAssertions.swift",
            "swift/WendyE2ETests/Tests/WendyE2ETests/LocalCLIAssertions.swift",
            "swift/WendyE2ETests/Tests/WendyE2ETests/FirstAppFixture.swift",
            "swift/WendyE2ETests/Tests/WendyE2ETests/WendyProjectOptimizeTests.swift",
        ]
        for event in ["push", "pull_request"] {
            let block = try workflowSection(event, in: cli)
            let lines = block.components(separatedBy: .newlines)
            guard let paths = lines.firstIndex(of: "    paths:") else {
                throw GateError.missing("\(event) path filters")
            }
            let patterns = lines[(paths + 1)...].prefix { $0.hasPrefix("      - ") }.map {
                String($0.dropFirst("      - ".count))
                    .trimmingCharacters(in: CharacterSet(charactersIn: "'\""))
            }
            for dependency in dependencies {
                #expect(
                    patterns.contains(where: { Self.matches(dependency, pattern: String($0)) }),
                    "\(event): \(dependency)"
                )
            }
            #expect(
                !patterns.contains(where: {
                    Self.matches("go/internal/cli/ordinary.go", pattern: String($0))
                })
            )
        }
    }

    @Test
    func `HTML overview renders before raw artifact upload`() throws {
        let action = try text(at: actionURL)
        let render = try #require(action.range(of: "    - name: Render Swift E2E overview (Unix)"))
        let upload = try #require(action.range(of: "    - name: Upload Swift E2E run (Unix)"))
        #expect(render.lowerBound < upload.lowerBound)
        let script = String(action[render.lowerBound..<upload.lowerBound])
        #expect(script.contains("!cancelled()"))
        #expect(script.contains("E2EAggregate.sh"))
        #expect(script.contains("E2EReport.sh"))
        #expect(!script.contains("E2EReview"))
    }

    @Test
    func `each run starts at most one follow-up and keeps a finished outcome`() throws {
        let outcomes = ["success", "failure", "cancelled", "skipped"]
        for macos in outcomes {
            for ubuntu in outcomes {
                for attempt in ["1", "2", "3"] {
                    for event in ["pull_request", "push", "workflow_dispatch"] {
                        for cancelled in [false, true] {
                            let results = try started(
                                [macos, ubuntu],
                                attempt: attempt,
                                event: event,
                                runCancelled: cancelled
                            )
                            #expect(!(results.0 && results.1))
                            if !cancelled && [macos, ubuntu] != ["skipped", "skipped"] {
                                #expect(results.0 || results.1)
                            }
                        }
                    }
                }
            }
        }
    }

    @Test
    func `pass recorder needs the same jobs as analysis`() throws {
        let source = try text(at: workflowURL)
        let analyze = try jobBlock("swift-e2e-analyze", in: source)
        let passed = try jobBlock("swift-e2e-passed", in: source)
        #expect(try needsBlock(analyze) == needsBlock(passed))
    }

    @Test
    func `report captures the review outcome before continue on error`() throws {
        let source = try text(at: workflowURL)
        #expect(source.contains("WENDY_E2E_REVIEW_OUTCOME: ${{ steps.ai-review.outcome }}"))
    }

    @Test
    func `report command reads the workflow outcome variable`() throws {
        let report = try text(
            at: product.appendingPathComponent(
                "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/ReportCommand.swift"
            )
        )
        #expect(report.contains("environment[\"WENDY_E2E_REVIEW_OUTCOME\"]"))
    }

    @Test(arguments: ["Swift E2E Tests", "Build products and release"])
    func `producer and reusable analysis agree on retry artifact`(caller: String) async throws {
        let action = try text(at: actionURL)
        let workflow = try text(at: workflowURL)
        let producerStep = try step(named: "Compute Swift E2E run ID (Unix)", indent: 4, in: action)
        #expect(producerStep.contains("id: e2e-run-unix"))
        let producer = try shellBody(of: producerStep, indent: 6)
        let analyze = try jobBlock("swift-e2e-analyze", in: workflow)
        let consumerStep = try step(named: "Compute Swift E2E run ID", indent: 6, in: analyze)
        #expect(consumerStep.contains("id: e2e-run"))
        let consumer = try shellBody(of: consumerStep, indent: 8)

        let root = try CoverageIO.temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: root) }
        let workflowID = try actionInputDefault(action, name: "workflow_id")
        var outputs: [String] = []
        for (index, script) in [producer, consumer].enumerated() {
            let output = root.appendingPathComponent(String(index))
            var environment = ProcessInfo.processInfo.environment
            environment["GITHUB_WORKFLOW"] = caller
            environment["GITHUB_RUN_ID"] = "123"
            environment["GITHUB_RUN_ATTEMPT"] = "2"
            environment["RUNNER_TEMP"] = root.path
            environment["WORKFLOW_ID"] = workflowID
            environment["TARGET_ID"] = "local-ubuntu-24"
            environment["GITHUB_OUTPUT"] = output.path
            let result = try CoverageIO.execute(
                ["/bin/bash", "-euo", "pipefail", "-c", script],
                cwd: root,
                environment: environment
            )
            #expect(result.status == 0, Comment(rawValue: result.error))
            outputs.append(try String(contentsOf: output, encoding: .utf8))
        }
        let runID = try #require(outputs[0].components(separatedBy: "run_id=").last)
            .components(separatedBy: .newlines).first
        let stable = try #require(runID).components(separatedBy: ".").dropLast(2).joined(
            separator: "."
        )
        #expect(outputs[1].contains("run_dir=\(root.path)/wendy/\(stable)"))
        #expect(outputs[1].contains("run_artifact_id=\(stable).run.0002"))
    }

    @Test(arguments: [Int32(0), Int32(23)])
    func `host setup preserves the runner owned attempt boundary`(exitStatus: Int32) throws {
        let action = try text(at: actionURL)
        let setupStep = try step(named: "Set up Swift E2E host (Unix)", indent: 4, in: action)
        let script = try shellBody(of: setupStep, indent: 6)
        let root = try CoverageIO.temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: root) }
        let setup = root.appendingPathComponent("swift/Scripts/E2ESetup.sh")
        try FileManager.default.createDirectory(
            at: setup.deletingLastPathComponent(),
            withIntermediateDirectories: true
        )
        try "echo real-setup-shell-receipt\nexit \(exitStatus)\n".write(
            to: setup,
            atomically: true,
            encoding: .utf8
        )
        let environment = [
            "RUNNER_TEMP": root.appendingPathComponent("runner-temp").path,
            "RUN_ID": "test-attempt",
            "PATH": ProcessInfo.processInfo.environment["PATH", default: "/usr/bin:/bin"],
        ]
        let result = try CoverageIO.execute(
            ["/bin/bash", "-c", script],
            cwd: root,
            environment: environment
        )
        #expect(result.status == exitStatus, Comment(rawValue: result.error))
        let run = root.appendingPathComponent("runner-temp/wendy/test-attempt")
        if exitStatus != 0 {
            let log = try String(
                contentsOf: run.appendingPathComponent("attempt.log"),
                encoding: .utf8
            )
            #expect(log.contains("real-setup-shell-receipt"))
            let manifest = try Data(contentsOf: run.appendingPathComponent("attempt.json"))
            let object = try #require(
                JSONSerialization.jsonObject(with: manifest) as? [String: Any]
            )
            #expect((object["exitStatus"] as? NSNumber)?.int32Value == exitStatus)
        } else {
            #expect(
                !FileManager.default.fileExists(atPath: run.path),
                "successful setup must not create a coverage attempt"
            )
        }
    }

    private func actionInputDefault(_ source: String, name: String) throws -> String {
        let lines = source.components(separatedBy: .newlines)
        guard let index = lines.firstIndex(of: "  \(name):") else {
            throw GateError.missing("input \(name)")
        }
        guard let value = lines[(index + 1)...].first(where: { $0.hasPrefix("    default: ") })
        else {
            throw GateError.missing("default for \(name)")
        }
        return String(value.dropFirst("    default: ".count)).trimmingCharacters(
            in: CharacterSet(charactersIn: "'\"")
        )
    }

    private func needsBlock(_ job: String) throws -> String {
        let lines = job.components(separatedBy: .newlines)
        guard let index = lines.firstIndex(of: "    needs:") else {
            throw GateError.missing("needs block")
        }
        return lines[(index + 1)...].prefix { $0.hasPrefix("      - ") }.joined(separator: "\n")
    }

    private static func matches(_ path: String, pattern: String) -> Bool {
        let escaped = NSRegularExpression.escapedPattern(for: pattern)
            .replacingOccurrences(of: "\\*", with: ".*")
            .replacingOccurrences(of: "\\?", with: ".")
        return path.range(of: "^\(escaped)$", options: .regularExpression) != nil
    }
}

private enum GateError: Error, CustomStringConvertible {
    case missing(String)
    var description: String {
        switch self {
        case .missing(let value): "Missing \(value)"
        }
    }
}

private enum GateValue: Equatable {
    case boolean(Bool)
    case string(String)
    case strings([String])
}

private struct GateExpression {
    private enum Token: Equatable {
        case identifier(String)
        case string(String)
        case and, or, equal, notEqual, not, leftParen, rightParen, comma
    }
    private let tokens: [Token]
    private let values: [String: GateValue]
    private var cursor = 0

    init(_ source: String, values: [String: GateValue]) throws {
        self.tokens = try Self.tokenize(source)
        self.values = values
    }

    mutating func evaluate() throws -> Bool {
        let value = try parseOr()
        guard cursor == tokens.count else { throw GateError.missing("end of condition") }
        guard case .boolean(let result) = value else { throw GateError.missing("boolean result") }
        return result
    }

    private mutating func parseOr() throws -> GateValue {
        var left = try parseAnd()
        while consume(.or) {
            let right = try parseAnd()
            left = .boolean(try boolean(left) || boolean(right))
        }
        return left
    }
    private mutating func parseAnd() throws -> GateValue {
        var left = try parseComparison()
        while consume(.and) {
            let right = try parseComparison()
            left = .boolean(try boolean(left) && boolean(right))
        }
        return left
    }
    private mutating func parseComparison() throws -> GateValue {
        let left = try parseUnary()
        if consume(.equal) { return .boolean(left == (try parseUnary())) }
        if consume(.notEqual) { return .boolean(left != (try parseUnary())) }
        return left
    }
    private mutating func parseUnary() throws -> GateValue {
        if consume(.not) { return .boolean(!(try boolean(parseUnary()))) }
        return try parsePrimary()
    }
    private mutating func parsePrimary() throws -> GateValue {
        guard cursor < tokens.count else { throw GateError.missing("expression value") }
        let token = tokens[cursor]
        cursor += 1
        switch token {
        case .leftParen:
            let value = try parseOr()
            guard consume(.rightParen) else { throw GateError.missing("closing parenthesis") }
            return value
        case .string(let value): return .string(value)
        case .identifier(let name):
            if consume(.leftParen) {
                if name == "contains" {
                    let collection = try parseOr()
                    guard consume(.comma) else { throw GateError.missing("contains comma") }
                    let sought = try parseOr()
                    guard consume(.rightParen), case .strings(let list) = collection,
                        case .string(let string) = sought
                    else { throw GateError.missing("contains arguments") }
                    return .boolean(list.contains(string))
                }
                guard consume(.rightParen) else { throw GateError.missing("function close") }
                switch name {
                case "always": return .boolean(true)
                case "cancelled": return values["run_cancelled"] ?? .boolean(false)
                default: throw GateError.missing("supported function \(name)")
                }
            }
            guard let value = values[name] else { throw GateError.missing("value \(name)") }
            return value
        default: throw GateError.missing("expression value")
        }
    }
    private func boolean(_ value: GateValue) throws -> Bool {
        guard case .boolean(let result) = value else { throw GateError.missing("boolean operand") }
        return result
    }
    private mutating func consume(_ token: Token) -> Bool {
        guard cursor < tokens.count, tokens[cursor] == token else { return false }
        cursor += 1
        return true
    }
    private static func tokenize(_ source: String) throws -> [Token] {
        let chars = Array(source)
        var index = 0
        var result: [Token] = []
        while index < chars.count {
            let char = chars[index]
            if char.isWhitespace {
                index += 1
                continue
            }
            if char == "'" {
                index += 1
                let start = index
                while index < chars.count && chars[index] != "'" { index += 1 }
                guard index < chars.count else { throw GateError.missing("closing quote") }
                result.append(.string(String(chars[start..<index])))
                index += 1
                continue
            }
            if index + 1 < chars.count {
                let pair = String(chars[index...index + 1])
                if pair == "&&" {
                    result.append(.and)
                    index += 2
                    continue
                }
                if pair == "||" {
                    result.append(.or)
                    index += 2
                    continue
                }
                if pair == "==" {
                    result.append(.equal)
                    index += 2
                    continue
                }
                if pair == "!=" {
                    result.append(.notEqual)
                    index += 2
                    continue
                }
            }
            switch char {
            case "!":
                result.append(.not)
                index += 1
            case "(":
                result.append(.leftParen)
                index += 1
            case ")":
                result.append(.rightParen)
                index += 1
            case ",":
                result.append(.comma)
                index += 1
            default:
                guard char.isLetter || char.isNumber || "_.*-".contains(char) else {
                    throw GateError.missing("valid token at \(char)")
                }
                let start = index
                while index < chars.count
                    && (chars[index].isLetter || chars[index].isNumber
                        || "_.*-".contains(chars[index]))
                { index += 1 }
                result.append(.identifier(String(chars[start..<index])))
            }
        }
        return result
    }
}
