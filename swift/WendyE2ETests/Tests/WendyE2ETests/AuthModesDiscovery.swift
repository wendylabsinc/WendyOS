import Foundation

/// Pure interpretation of captured target observations. These parsers do not
/// browse, publish, authenticate a target or establish physical discovery proof.
enum AuthModesDiscovery {
    enum Shape: String, CaseIterable, Sendable {
        case open, closed, enrolled
    }

    struct TXTObservation: Equatable, Sendable {
        let resolvedHost: String
        let access: Shape
    }

    enum Failure: Error {
        case invalidTarget
        case missingOrDuplicatedTarget
        case unrelatedDiagnostic
        case unexpectedDisplay
        case ambiguousResponse
        case unrelatedResponse
    }

    struct Target: Sendable {
        let instance: String
        let host: String
        let shape: Shape

        init(instance: String, host: String, shape: Shape) throws {
            guard !instance.isEmpty, host.hasSuffix(".local"),
                !instance.utf8.contains(where: { [0, 10, 13].contains($0) }),
                !host.utf8.contains(where: { [0, 10, 13].contains($0) })
            else { throw Failure.invalidTarget }
            self.instance = instance
            self.host = host
            self.shape = shape
        }
    }

    private static func withoutTrailingDots(_ text: String) -> String {
        var result = text
        while result.last == "." { result.removeLast() }
        return result
    }

    static func txt(_ output: String, host: String, shape: Shape) throws -> TXTObservation? {
        let answer = try NSRegularExpression(
            pattern: #"can be reached at\s+([^\s:]+):([0-9]+)"#,
            options: [.caseInsensitive]
        )
        let range = NSRange(output.startIndex..<output.endIndex, in: output)
        guard let match = answer.firstMatch(in: output, range: range),
            let nameRange = Range(match.range(at: 1), in: output)
        else { return nil }
        let resolved = withoutTrailingDots(String(output[nameRange]))
        let expected = withoutTrailingDots(host)
        guard resolved.lowercased() == expected.lowercased() else { return nil }
        let shapes = output.split(whereSeparator: \.isWhitespace).compactMap { token -> String? in
            let pair = token.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false)
            return pair.count == 2 && pair[0] == "access" ? String(pair[1]) : nil
        }
        guard !shapes.isEmpty, Set(shapes) == [shape.rawValue] else { return nil }
        return TXTObservation(resolvedHost: resolved, access: shape)
    }

    /// One exact DNS-SD resolution on the caller-selected interface. Unlike the
    /// legacy host/shape parser, this binds TXT to its own service response.
    static func resolvedTXT(
        _ output: String,
        target: Target,
        interfaceIndex: UInt32
    ) throws -> TXTObservation? {
        guard interfaceIndex > 0 else { throw Failure.invalidTarget }
        let lines = output.split(whereSeparator: \.isNewline).map(String.init)
        let answers = lines.indices.filter {
            lines[$0].localizedCaseInsensitiveContains("can be reached at")
        }
        guard !answers.isEmpty else { return nil }
        guard answers.count == 1 else { throw Failure.ambiguousResponse }
        let index = answers[0]
        let service = target.instance + "._wendyos._udp.local."
        let expression = try NSRegularExpression(
            pattern: #"(?:^|\s)"# + NSRegularExpression.escapedPattern(for: service)
                + #"\s+can be reached at\s+([^\s:]+):([0-9]+)\s+\(interface ([0-9]+)\)(?:\s+Flags:\s*[0-9A-Fa-f]+)?\s*$"#,
            options: [.caseInsensitive]
        )
        let line = lines[index]
        guard
            let answer = expression.firstMatch(
                in: line,
                range: NSRange(line.startIndex..<line.endIndex, in: line)
            ),
            let interfaceRange = Range(answer.range(at: 3), in: line),
            UInt32(line[interfaceRange]) == interfaceIndex
        else { throw Failure.unrelatedResponse }
        for preamble in lines[..<index] {
            let text = preamble.trimmingCharacters(in: .whitespaces)
            guard
                text == "Lookup " + service || text.hasPrefix("DATE:")
                    || text.hasPrefix("Timestamp") || text == "Using interface \(interfaceIndex)"
            else { throw Failure.unrelatedResponse }
        }
        let body = lines[(index + 1)...]
        for txtLine in body {
            let tokens = txtLine.split(whereSeparator: \.isWhitespace)
            guard !tokens.isEmpty, tokens.allSatisfy({ $0.contains("=") }) else {
                throw Failure.unrelatedResponse
            }
        }
        return try txt(
            ([line] + body).joined(separator: "\n"),
            host: target.host,
            shape: target.shape
        )
    }

    enum ClosedDisplay: Equatable {
        case closed
        case missingClosedMarker
    }

    static func closedDisplay(
        _ table: String,
        service: String,
        address: String
    ) throws -> ClosedDisplay {
        let name = try NSRegularExpression(
            pattern: #"(?<![\w.-])"# + NSRegularExpression.escapedPattern(for: service)
                + #"(?![\w.-])"#
        )
        let ip = try NSRegularExpression(
            pattern: #"(?<![\d.])"# + NSRegularExpression.escapedPattern(for: address)
                + #"(?![\d.])"#
        )
        let lines = table.split(whereSeparator: \.isNewline).map(String.init)
        let rows = lines.filter { line in
            let range = NSRange(line.startIndex..<line.endIndex, in: line)
            return name.firstMatch(in: line, range: range) != nil
                && ip.firstMatch(in: line, range: range) != nil
        }
        guard rows.count == 1 else { throw Failure.missingOrDuplicatedTarget }
        if table.range(
            of: #"warning|error|failed|timed out|panic:"#,
            options: [.regularExpression, .caseInsensitive]
        ) != nil {
            throw Failure.unrelatedDiagnostic
        }
        let legends = lines.map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { $0.hasPrefix("● provisioned") }
        if rows[0].contains("◐") && !rows[0].contains("○") && !rows[0].contains("●")
            && legends == ["● provisioned  ○ unprovisioned  ◐ closed (trusted keys only)"]
        {
            return .closed
        }
        guard rows[0].contains("○"), !rows[0].contains("◐"), !rows[0].contains("●"),
            !table.contains("◐ closed (trusted keys only)"),
            legends == ["● provisioned  ○ unprovisioned"]
        else { throw Failure.unexpectedDisplay }
        return .missingClosedMarker
    }
}
