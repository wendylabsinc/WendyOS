import ArgumentParser
import Foundation

/// A mixed run uses one measured CLI+Agent map. Every attempt keeps its own collector and participants.
enum CLIOnlyCoverage {
    static func isFull(_ source: [String: Any]) -> Bool {
        guard let packages = source["packages"] as? [String: [String]] else { return false }
        return Set(packages.keys) == ["wendy", "wendy-agent"]
    }

    private static func cliBuild(_ source: [String: Any]) throws -> (String, Substring) {
        guard let packages = source["packages"] as? [String: [String]],
            let binaries = source["binaries"] as? [String: [String: Any]],
            Set(binaries.keys) == Set(packages.keys),
            let hash = binaries["wendy"]?["sha256"] as? String,
            hash.count == 64, hash.allSatisfy(\.isHexDigit),
            let info = binaries["wendy"]?["buildInfo"] as? String,
            let header = info.split(separator: "\n").first,
            let separator = header.range(of: ": go", options: .backwards),
            info.contains("\n\tpath\t"), info.contains("-cover=true")
        else { throw ValidationError("Missing covered CLI binary identity") }
        // go version -m prefixes the build record with the attempt-local executable path.
        return (hash, info[separator.upperBound...])
    }

    static func validate(_ source: [String: Any], against full: [String: Any]) throws {
        guard isFull(full),
            source["revision"] as? String == full["revision"] as? String,
            source["sourceID"] as? String == full["sourceID"] as? String,
            source["counterMode"] as? String == full["counterMode"] as? String,
            try cliBuild(source) == cliBuild(full),
            let packages = source["packages"] as? [String: [String]],
            let fullPackages = full["packages"] as? [String: [String]],
            let cliPackages = fullPackages["wendy"],
            let files = source["files"] as? [String: [String: Any]],
            let fullFiles = full["files"] as? [String: [String: Any]]
        else { throw ValidationError("Incompatible coverage source or CLI build identity") }
        let cliOnly = Set(packages.keys) == ["wendy"]
        let linked = Set(cliPackages)
        let expected =
            cliOnly
            ? fullFiles.filter {
                guard let slash = $0.key.lastIndex(of: "/") else { return false }
                return linked.contains(String($0.key[..<slash]))
            } : fullFiles
        guard packages == (cliOnly ? ["wendy": cliPackages] : fullPackages),
            try JSONSerialization.data(withJSONObject: files, options: [.sortedKeys])
                == JSONSerialization.data(withJSONObject: expected, options: [.sortedKeys])
        else { throw ValidationError("Incompatible linked CLI package or file scope") }
    }

    /// The weights include zero-hit blocks. Counts come only from the native merger.
    static func blockMap(_ profile: URL) throws -> [String: Int] {
        let lines = CoverageIO.lines(try String(contentsOf: profile, encoding: .utf8))
        guard lines.first == "mode: atomic" else {
            throw ValidationError("Invalid coverage counter mode")
        }
        var weights: [String: Int] = [:]
        for line in lines.dropFirst() {
            let block = try GoCoverageBlock(line)
            guard block.statements >= 0,
                weights.updateValue(block.statements, forKey: block.location) == nil
            else { throw ValidationError("Invalid weighted coverage block: " + block.location) }
        }
        return weights
    }

    static func profile(
        _ attempts: [AggregateCoverageAttempt],
        reference: AggregateCoverageAttempt,
        destination: URL
    ) throws -> [String: Any] {
        guard isFull(reference.source), !reference.passingNatives.isEmpty,
            attempts.contains(where: { !isFull($0.source) })
        else {
            throw ValidationError(
                "Mixed coverage requires a passing CLI+Agent reference and a CLI-only scope"
            )
        }
        let temp = try CoverageIO.temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: temp) }
        func map(_ capture: AggregateCoverageAttempt) throws -> [String: Int] {
            var directory = capture.scratch.appendingPathComponent("coverage")
            if capture.passingNatives.count != capture.natives.count {
                directory = try CoverageIO.temporaryDirectory(in: temp)
                _ = try GoCoverage.profile(
                    capture.passingNatives,
                    destination: directory,
                    source: capture.source
                )
            }
            return try blockMap(directory.appendingPathComponent("coverage.out"))
        }
        let full = try map(reference)
        guard !full.isEmpty else { throw ValidationError("Empty CLI+Agent reference profile") }
        for capture in attempts {
            try validate(capture.source, against: reference.source)
            if capture.input == reference.input || capture.passingNatives.isEmpty { continue }
            let files = capture.source["files"] as! [String: Any]
            let expected =
                isFull(capture.source)
                ? full
                : full.filter { location, _ in
                    guard let colon = location.lastIndex(of: ":") else { return false }
                    return files[String(location[..<colon])] != nil
                }
            guard try map(capture) == expected else {
                throw ValidationError(
                    "Incompatible weighted coverage blocks: " + capture.input.lastPathComponent
                )
            }
        }
        let summary = try GoCoverage.profile(
            attempts.flatMap(\.passingNatives),
            destination: temp,
            source: reference.source
        )
        let merged = temp.appendingPathComponent("coverage.out")
        guard try blockMap(merged) == full else {
            throw ValidationError("Merged coverage changed the reference block map")
        }
        try FileManager.default.createDirectory(at: destination, withIntermediateDirectories: true)
        try FileManager.default.copyItem(
            at: reference.scratch.appendingPathComponent("coverage/source.json"),
            to: destination.appendingPathComponent("source.json")
        )
        try FileManager.default.copyItem(
            at: merged,
            to: destination.appendingPathComponent("coverage.out")
        )
        return summary
    }
}
