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

struct RunObservationIdentity {
    var key: RunTestKey
    var sourceFilePath: String?
}

/// Older recordings carry their explicit identity in the header instead of test.json.
func loadRunObservationIdentity(in observation: URL) throws -> RunObservationIdentity? {
    if FileManager.default.fileExists(
        atPath: observation.appendingPathComponent(e2eTestMetadataFileName).path
    ) {
        let metadata = try loadE2ETestMetadata(in: observation)
        return RunObservationIdentity(
            key: RunTestKey(suite: metadata.suiteName, function: metadata.functionName),
            sourceFilePath: metadata.sourceFilePath
        )
    }
    let recording = observation.appendingPathComponent("recording.md")
    guard FileManager.default.fileExists(atPath: recording.path) else { return nil }
    let header =
        try String(contentsOf: recording, encoding: .utf8)
        .replacingOccurrences(of: "\r\n", with: "\n")
        .components(separatedBy: "\n---").first ?? ""
    func field(_ name: String) -> String? {
        let prefix = "- \(name): `"
        let values = header.components(separatedBy: .newlines).filter {
            $0.hasPrefix("- \(name):")
        }
        guard values.count == 1, values[0].hasPrefix(prefix), values[0].hasSuffix("`") else {
            return nil
        }
        return String(values[0].dropFirst(prefix.count).dropLast())
    }
    guard let suite = field("Suite"), !suite.isEmpty,
        let function = field("Function"), !function.isEmpty,
        let test = field("Test"), !test.isEmpty
    else { return nil }
    let key = RunTestKey(suite: suite, function: function)
    guard key.name == test else { return nil }
    let source = field("Source").flatMap { path -> String? in
        let relative: String
        if path.hasPrefix("Tests/") {
            relative = path
        } else if let range = path.range(of: "/Tests/", options: .backwards) {
            relative = String(path[range.lowerBound...].dropFirst())
        } else {
            return nil
        }
        guard !relative.split(separator: "/").contains("..") else { return nil }
        return relative
    }
    return RunObservationIdentity(key: key, sourceFilePath: source)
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
    var observations: [URL] = []
    for suite in try directoryChildren(of: e2eObservationsRootURL(in: runURL)) {
        guard !isE2EReviewDirectoryName(suite.lastPathComponent) else { continue }
        for test in try directoryChildren(of: suite) {
            for target in try directoryChildren(of: test) {
                observations += try directoryChildren(of: target)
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
            let identity = try loadRunObservationIdentity(in: observation)
            let testDirectory = observation.deletingLastPathComponent().deletingLastPathComponent()
            let key =
                identity?.key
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
                    sourceFilePath: identity?.sourceFilePath,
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
        cases[key] = E2ERunOverviewIssueAttempt(
            attempt: url.deletingLastPathComponent().lastPathComponent,
            status: !failures.isEmpty ? .failed : !skips.isEmpty ? .skipped : .passed,
            durationSeconds: duration.flatMap { $0.isFinite && $0 >= 0 ? $0 : nil },
            detail: details.isEmpty ? nil : details.joined(separator: "\n"),
            artifacts: artifacts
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
