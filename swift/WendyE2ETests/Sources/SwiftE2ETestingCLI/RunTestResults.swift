import ArgumentParser
import Foundation

#if canImport(FoundationXML)
    import FoundationXML
#endif

struct RunTestKey: Hashable {
    var suite: String
    var name: String
    // Labels distinguish Swift Testing function identities even when the card titles coincide.
    var labels = ""
    var isRecordingPath = false

    init(suite: String, function: String) {
        self.suite = suite
        if let suffix = function.range(of: #"\((?:\w+:)*\)$"#, options: .regularExpression) {
            let arguments = String(function[suffix])
            labels = arguments == "()" ? "" : arguments
            name = stripBackticks(String(function[..<suffix.lowerBound]))
        } else {
            name = stripBackticks(function)
        }
    }

    init(suite: String, name: String, isRecordingPath: Bool = false) {
        self.suite = suite
        self.name = name
        self.isRecordingPath = isRecordingPath
    }
}

struct RunTestAttempt {
    var target: String
    var sourceFilePath: String?
    var observationURL: URL?
    var result: E2ERunOverviewIssueAttempt
}

private struct AttemptLocation: Hashable {
    let target: String
    let attempt: String

    init(_ directory: URL) {
        target = directory.deletingLastPathComponent().lastPathComponent
        attempt = directory.lastPathComponent
    }
}

func runObservationDirectories(in runURL: URL) throws -> [URL] {
    func children(of parent: URL) throws -> [URL] {
        try directoryChildren(of: parent).filter { !isE2EReviewDirectoryName($0.lastPathComponent) }
    }

    var observations: [URL] = []
    for suite in try children(of: e2eObservationsRootURL(in: runURL)) {
        for test in try children(of: suite) {
            for target in try children(of: test) {
                observations += try children(of: target)
            }
        }
    }
    return observations
}

/// Join each attempt's native results to its optional recordings, including filtered retries.
func loadRunTestAttempts(in runURL: URL) throws -> [RunTestKey: [RunTestAttempt]] {
    let observations = try Dictionary(
        grouping: runObservationDirectories(in: runURL),
        by: AttemptLocation.init
    )
    let attempts = try runAttemptArtifactURLsByTarget(in: runURL).values.flatMap {
        $0.map(AttemptLocation.init)
    }
    var tests: [RunTestKey: [RunTestAttempt]] = [:]
    for location in Set(attempts).union(observations.keys) {
        let target = location.target
        let attempt = e2eAttemptArtifactsURL(
            in: runURL,
            targetName: target,
            attempt: location.attempt
        )
        guard e2eAttemptInfrastructureFailureDetail(at: attempt) == nil else { continue }
        let xunit = e2eAttemptXUnitURL(at: attempt)
        let artifacts = E2ERunOverviewArtifacts(
            testResults: xunit.map { relativePath(from: runURL, to: $0) }
        )
        var cases = try xunit.map { try readNativeCases(at: $0, artifacts: artifacts) } ?? [:]
        for observation in observations[location, default: []] {
            let metadata =
                FileManager.default.fileExists(
                    atPath: observation.appendingPathComponent(e2eTestMetadataFileName).path
                )
                ? try loadE2ETestMetadata(in: observation) : nil
            let testDirectory = observation.deletingLastPathComponent().deletingLastPathComponent()
            let key =
                metadata.map { RunTestKey(suite: $0.suiteName, function: $0.functionName) }
                ?? RunTestKey(
                    suite: testDirectory.deletingLastPathComponent().lastPathComponent,
                    name: testDirectory.lastPathComponent,
                    isRecordingPath: true
                )
            var result =
                cases.removeValue(forKey: key)
                ?? E2ERunOverviewIssueAttempt(
                    attempt: attempt.lastPathComponent,
                    status: .unknown,
                    detail: "No Swift Testing result was found for this test in this attempt.",
                    artifacts: artifacts
                )
            result.artifacts.recording = observationFilePath(
                fileName: "recording.md",
                attemptURL: observation,
                runURL: runURL
            )
            result.artifacts.shell = observationFilePath(
                fileName: "recording.sh.txt",
                attemptURL: observation,
                runURL: runURL
            )
            tests[key, default: []].append(
                RunTestAttempt(
                    target: target,
                    sourceFilePath: metadata?.sourceFilePath,
                    observationURL: observation,
                    result: result
                )
            )
        }
        for (key, result) in cases {
            tests[key, default: []].append(RunTestAttempt(target: target, result: result))
        }
    }
    return tests
}

private func readNativeCases(
    at url: URL,
    artifacts: E2ERunOverviewArtifacts
) throws
    -> [RunTestKey: E2ERunOverviewIssueAttempt]
{
    let document = try XMLDocument(
        data: Data(contentsOf: url),
        options: [.nodeLoadExternalEntitiesNever]
    )
    var cases: [RunTestKey: E2ERunOverviewIssueAttempt] = [:]
    let nativeIssues = try NativeIssues.load(at: url.deletingLastPathComponent())
    let issuesByKey = Dictionary(grouping: nativeIssues.cases) {
        RunTestKey(suite: $0.suite, function: $0.test)
    }
    for node in try document.nodes(forXPath: "//testcase") {
        guard let test = node as? XMLElement,
            let classname = test.attribute(forName: "classname")?.stringValue,
            let name = test.attribute(forName: "name")?.stringValue
        else { continue }
        // Card sources belong to the WendyE2ETests target. Older producers may omit the module.
        guard classname.hasPrefix("WendyE2ETests.") || !classname.contains(".") else { continue }
        let key = RunTestKey(suite: normalizedClassname(classname), function: name)
        guard cases[key] == nil else {
            throw ValidationError("Ambiguous xUnit test \(classname).\(name) in \(url.path)")
        }

        let failures = test.elements(forName: "failure") + test.elements(forName: "error")
        let skips = test.elements(forName: "skipped")
        let details = (failures + skips).flatMap { issue -> [String] in
            let message = issue.attribute(forName: "message")?.stringValue
            let body = issue.stringValue?.trimmingCharacters(in: .whitespacesAndNewlines)
            return [message, body == message ? nil : body].compactMap { $0 }.filter { !$0.isEmpty }
        }
        let duration = test.attribute(forName: "time")?.stringValue.flatMap(Double.init)
        let issues = issuesByKey[key, default: []]
        let unexpectedPasses = issues.reduce(0) { $0 + $1.unexpectedPasses }
        let status: E2ERunOverviewStatus
        if unexpectedPasses > 0 {
            status = issues.contains { $0.otherFailures > 0 } ? .failed : .unexpectedPass
        } else if !failures.isEmpty {
            status = .failed
        } else if !skips.isEmpty {
            status = .skipped
        } else {
            status = issues.contains { $0.knownIssues > 0 } ? .knownIssue : .passed
        }
        cases[key] = E2ERunOverviewIssueAttempt(
            attempt: url.deletingLastPathComponent().lastPathComponent,
            status: status,
            durationSeconds: duration.flatMap { $0.isFinite && $0 >= 0 ? $0 : nil },
            detail: details.isEmpty ? nil : details.joined(separator: "\n"),
            artifacts: artifacts,
            unexpectedPasses: unexpectedPasses > 0 ? unexpectedPasses : nil
        )
    }
    return cases
}

private func observationFilePath(fileName: String, attemptURL: URL, runURL: URL) -> String? {
    let fileURL = attemptURL.appendingPathComponent(fileName)
    guard FileManager.default.fileExists(atPath: fileURL.path) else {
        return nil
    }
    return relativePath(from: runURL, to: fileURL)
}
