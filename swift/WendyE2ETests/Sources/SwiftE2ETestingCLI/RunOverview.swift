import ArgumentParser
import Foundation

let e2eRunOverviewFileName = "overview.json"
let e2eRunOverviewSchemaID = "wendy.e2e.overview.v1"

struct E2ERunOverview: Codable, Sendable {
    var schema: String
    var generatedAt: String
    var summary: E2ERunOverviewSummary
    var targets: [E2ERunOverviewTarget]
    var noteworthy: E2ERunOverviewNoteworthy
}

struct E2ERunOverviewSummary: Codable, Sendable {
    var tests: Int
    var testTargets: Int
    var attemptResults: Int
    var commands: Int
    var passed: Int
    var flaked: Int
    var failed: Int
    var skipped: Int
    var unknown: Int
}

struct E2ERunOverviewTarget: Codable, Sendable {
    var name: String
    var outcome: E2ERunOverviewOutcome
    var attempts: Int
    var tests: Int
    var passed: Int
    var flaked: Int
    var failed: Int
    var skipped: Int
    var unknown: Int
}

struct E2ERunOverviewArtifacts: Codable, Sendable {
    var recording: String?
    var shell: String?
    var testResults: String?
}

struct E2ERunOverviewNoteworthy: Codable, Sendable {
    var deterministicFailures: [E2ERunOverviewIssue]
    var flakes: [E2ERunOverviewIssue]
    var unknowns: [E2ERunOverviewIssue]
}

struct E2ERunOverviewIssue: Codable, Sendable {
    var suite: String
    var test: String
    var target: String
    var outcome: E2ERunOverviewOutcome
    var attempts: [E2ERunOverviewIssueAttempt]
}

struct E2ERunOverviewIssueAttempt: Codable, Sendable {
    var attempt: String
    var status: E2ERunOverviewStatus
    var durationSeconds: Double?
    var detail: String?
    var artifacts: E2ERunOverviewArtifacts
}

enum E2ERunOverviewOutcome: String, Codable, Sendable {
    case passed = "PASSED"
    case flaked = "FLAKED"
    case failed = "FAILED"
    case skipped = "SKIPPED"
    case unknown = "UNKNOWN"
}

enum E2ERunOverviewStatus: String, Codable, Sendable {
    case passed = "PASSED"
    case failed = "FAILED"
    case skipped = "SKIPPED"
    case unknown = "UNKNOWN"
}

@discardableResult
func writeRunOverview(in runURL: URL) throws -> E2ERunOverview {
    let overview = try makeRunOverview(in: runURL)
    let outputURL = runOverviewURL(in: runURL)
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
    let data = try encoder.encode(overview)
    try data.write(to: outputURL, options: .atomic)
    return overview
}

func loadRunOverview(in runURL: URL) throws -> E2ERunOverview? {
    let url = runOverviewURL(in: runURL)
    guard FileManager.default.fileExists(atPath: url.path) else {
        return nil
    }
    let data = try Data(contentsOf: url)
    let overview = try JSONDecoder().decode(E2ERunOverview.self, from: data)
    guard overview.schema == e2eRunOverviewSchemaID else {
        throw ValidationError("Run overview has unsupported schema: \(url.path)")
    }
    return overview
}

func ensureRunOverview(in runURL: URL) throws -> E2ERunOverview {
    if let overview = try loadRunOverview(in: runURL) {
        return overview
    }
    return try writeRunOverview(in: runURL)
}

func runOverviewURL(in runURL: URL) -> URL {
    runURL.appendingPathComponent(e2eRunOverviewFileName)
}

private struct OverviewOutcomeCounts {
    var passed = 0
    var flaked = 0
    var failed = 0
    var skipped = 0
    var unknown = 0

    mutating func add(_ outcome: E2ERunOverviewOutcome) {
        switch outcome {
        case .passed:
            passed += 1
        case .flaked:
            flaked += 1
        case .failed:
            failed += 1
        case .skipped:
            skipped += 1
        case .unknown:
            unknown += 1
        }
    }
}

private struct OverviewTargetAccumulator {
    var attempts: Set<String> = []
    var tests = 0
    var counts = OverviewOutcomeCounts()
}

private func makeRunOverview(in runURL: URL) throws -> E2ERunOverview {
    var targetAccumulators: [String: OverviewTargetAccumulator] = [:]
    var failedAttemptsByTarget: [String: Set<String>] = [:]
    var summaryCounts = OverviewOutcomeCounts()
    var testTargetCount = 0
    var attemptResultCount = 0
    var commandCount = 0
    var deterministicFailures: [E2ERunOverviewIssue] = []
    var flakes: [E2ERunOverviewIssue] = []
    var unknowns: [E2ERunOverviewIssue] = []

    let tests = try loadRunTestAttempts(in: runURL)
    for (key, rows) in tests {
        let recording = rows.compactMap(\.observationURL).sorted { $0.path < $1.path }.first
        let testDirectory = recording?.deletingLastPathComponent().deletingLastPathComponent()
        for (targetName, targetRows) in Dictionary(grouping: rows, by: \.target) {
            let attempts = targetRows.map(\.result).sorted { $0.attempt < $1.attempt }
            attemptResultCount += attempts.count
            for url in targetRows.compactMap(\.observationURL) {
                commandCount += try overviewCommandCount(attemptURL: url)
            }
            let outcome = overviewOutcome(for: attempts.map(\.status))
            testTargetCount += 1
            summaryCounts.add(outcome)
            var targetAccumulator = targetAccumulators[
                targetName,
                default: OverviewTargetAccumulator()
            ]
            targetAccumulator.attempts.formUnion(attempts.map(\.attempt))
            failedAttemptsByTarget[targetName, default: []].formUnion(
                attempts.filter { $0.status == .failed }.map(\.attempt)
            )
            targetAccumulator.tests += 1
            targetAccumulator.counts.add(outcome)
            targetAccumulators[targetName] = targetAccumulator

            let issue = E2ERunOverviewIssue(
                suite: testDirectory?.deletingLastPathComponent().lastPathComponent
                    ?? slug(key.suite),
                test: testDirectory?.lastPathComponent ?? slug(key.name + key.labels),
                target: targetName,
                outcome: outcome,
                attempts: attempts
            )
            switch outcome {
            case .failed:
                deterministicFailures.append(issue)
            case .flaked:
                flakes.append(issue)
            case .unknown:
                unknowns.append(issue)
            case .passed, .skipped:
                break
            }
        }
    }

    for targetURL in try directoryChildren(of: e2eAttemptArtifactsRootURL(in: runURL)) {
        let targetName = targetURL.lastPathComponent
        let failedAttempts = failedAttemptsByTarget[targetName, default: []]
        for attemptURL in try directoryChildren(of: targetURL) {
            let attemptName = attemptURL.lastPathComponent
            guard !failedAttempts.contains(attemptName) else {
                continue
            }
            let infrastructureFailure = e2eAttemptInfrastructureFailureDetail(at: attemptURL)
            let exitStatus = e2eAttemptExitStatus(at: attemptURL)
            guard infrastructureFailure != nil || (exitStatus != nil && exitStatus != 0) else {
                continue
            }

            var targetAccumulator = targetAccumulators[
                targetName,
                default: OverviewTargetAccumulator()
            ]
            targetAccumulator.attempts.insert(attemptName)
            targetAccumulator.counts.failed += 1
            targetAccumulators[targetName] = targetAccumulator
            summaryCounts.failed += 1
            attemptResultCount += 1
        }
    }

    let targets = targetAccumulators.map { targetName, accumulator in
        E2ERunOverviewTarget(
            name: targetName,
            outcome: overviewTargetOutcome(for: accumulator.counts),
            attempts: accumulator.attempts.count,
            tests: accumulator.tests,
            passed: accumulator.counts.passed,
            flaked: accumulator.counts.flaked,
            failed: accumulator.counts.failed,
            skipped: accumulator.counts.skipped,
            unknown: accumulator.counts.unknown
        )
    }.sorted { $0.name < $1.name }

    return E2ERunOverview(
        schema: e2eRunOverviewSchemaID,
        generatedAt: ISO8601DateFormatter().string(from: Date()),
        summary: E2ERunOverviewSummary(
            tests: tests.count,
            testTargets: testTargetCount,
            attemptResults: attemptResultCount,
            commands: commandCount,
            passed: summaryCounts.passed,
            flaked: summaryCounts.flaked,
            failed: summaryCounts.failed,
            skipped: summaryCounts.skipped,
            unknown: summaryCounts.unknown
        ),
        targets: targets,
        noteworthy: E2ERunOverviewNoteworthy(
            deterministicFailures: deterministicFailures.sorted(by: overviewIssueSort),
            flakes: flakes.sorted(by: overviewIssueSort),
            unknowns: unknowns.sorted(by: overviewIssueSort)
        )
    )
}

private func overviewCommandCount(attemptURL: URL) throws -> Int {
    let recordURL = attemptURL.appendingPathComponent("recording.md")
    guard FileManager.default.fileExists(atPath: recordURL.path) else { return 0 }
    let text = try String(contentsOf: recordURL, encoding: .utf8)
    return text.components(separatedBy: "\n## Command").count - 1
}

func overviewOutcome(for statuses: [E2ERunOverviewStatus]) -> E2ERunOverviewOutcome {
    guard !statuses.isEmpty else { return .unknown }

    let passed = statuses.contains(.passed)
    let failed = statuses.contains(.failed)
    let skipped = statuses.contains(.skipped)
    let unknown = statuses.contains(.unknown)

    if skipped && !passed && !failed && !unknown {
        return .skipped
    }
    if passed && failed {
        return .flaked
    }
    if passed && !failed && !skipped && !unknown {
        return .passed
    }
    if failed && !passed && !skipped && !unknown {
        return .failed
    }
    return .unknown
}

private func overviewTargetOutcome(for counts: OverviewOutcomeCounts) -> E2ERunOverviewOutcome {
    if counts.failed > 0 { return .failed }
    if counts.unknown > 0 { return .unknown }
    if counts.flaked > 0 { return .flaked }
    if counts.passed > 0 { return .passed }
    if counts.skipped > 0 { return .skipped }
    return .unknown
}

private func overviewIssueSort(
    _ lhs: E2ERunOverviewIssue,
    _ rhs: E2ERunOverviewIssue
) -> Bool {
    if lhs.suite != rhs.suite { return lhs.suite < rhs.suite }
    if lhs.test != rhs.test { return lhs.test < rhs.test }
    return lhs.target < rhs.target
}
