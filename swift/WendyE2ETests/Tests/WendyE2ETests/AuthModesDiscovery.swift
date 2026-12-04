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
        let serviceType: String

        init(
            instance: String,
            host: String,
            shape: Shape,
            serviceType: String = "_wendyos._udp"
        ) throws {
            guard !instance.isEmpty, host.hasSuffix(".local"),
                !instance.utf8.contains(where: { [0, 10, 13].contains($0) }),
                !host.utf8.contains(where: { [0, 10, 13].contains($0) }),
                serviceType.range(
                    of: #"^_[A-Za-z0-9-]+\._(?:udp|tcp)$"#,
                    options: .regularExpression
                ) != nil
            else { throw Failure.invalidTarget }
            self.instance = instance
            self.host = host
            self.shape = shape
            self.serviceType = serviceType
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
        let service = target.instance + "." + target.serviceType + ".local."
        let expression = try NSRegularExpression(
            pattern:
                #"^(?:[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}\s+)?([^\s]+)\s+can be reached at\s+([^\s:]+):([0-9]+)\s+\(interface (-?[0-9]+)\)(?:\s+Flags:\s*[0-9A-Fa-f]+)?\s*$"#,
            options: [.caseInsensitive]
        )
        let line = lines[index]
        guard
            let answer = expression.firstMatch(
                in: line,
                range: NSRange(line.startIndex..<line.endIndex, in: line)
            ),
            let serviceRange = Range(answer.range(at: 1), in: line),
            try presentationName(String(line[serviceRange])).lowercased() == service.lowercased(),
            let interfaceRange = Range(answer.range(at: 4), in: line),
            let signedIndex = Int32(line[interfaceRange]),
            UInt32(bitPattern: signedIndex) == interfaceIndex
        else { throw Failure.unrelatedResponse }
        for preamble in lines[..<index] {
            let text = preamble.trimmingCharacters(in: .whitespaces)
            let startup =
                text.range(
                    of: #"^[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}\s+\.\.\.STARTING\.\.\.$"#,
                    options: .regularExpression
                ) != nil
            guard
                text == "Lookup " + service || text.hasPrefix("DATE:")
                    || text.hasPrefix("Timestamp")
                    || text == "Using interface \(Int32(bitPattern: interfaceIndex))"
                    || (interfaceIndex == UInt32.max && text == "Using LocalOnly") || startup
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

    /// DNS-SD presentation uses decimal byte escapes (for example \032 for a
    /// space), plus escaped literal punctuation. It is not URL or octal encoding.
    private static func presentationName(_ text: String) throws -> String {
        let bytes = Array(text.utf8)
        var decoded: [UInt8] = []
        var index = 0
        while index < bytes.count {
            guard bytes[index] == 92 else {
                decoded.append(bytes[index])
                index += 1
                continue
            }
            index += 1
            guard index < bytes.count else { throw Failure.unrelatedResponse }
            if index + 2 < bytes.count
                && bytes[index...index + 2].allSatisfy({ (48...57).contains($0) })
            {
                let number =
                    Int(bytes[index] - 48) * 100 + Int(bytes[index + 1] - 48) * 10
                    + Int(bytes[index + 2] - 48)
                guard number <= 255 else { throw Failure.unrelatedResponse }
                decoded.append(UInt8(number))
                index += 3
            } else {
                decoded.append(bytes[index])
                index += 1
            }
        }
        guard let name = String(validating: decoded, as: UTF8.self) else {
            throw Failure.unrelatedResponse
        }
        return name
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

    struct AvahiService: Equatable, Sendable {
        let instance, host, address, interface: String
        let port: Int
        let txt: [String: String]
    }

    /// Native avahi-browse -prtk: bind the resolved instance, SRV and TXT from
    /// the selected client interface. Presence-only rows never prove resolution.
    static func avahiService(
        _ output: String,
        instance: String,
        interface: String,
        address: String,
        serviceType: String = "_wendyos._udp"
    ) throws -> AvahiService {
        var resolved: [AvahiService] = []
        for line in output.split(whereSeparator: \.isNewline) {
            let fields = line.split(separator: ";", maxSplits: 9, omittingEmptySubsequences: false)
                .map(String.init)
            guard fields.count >= 6 else { throw Failure.unrelatedResponse }
            let foundInstance = try presentationName(fields[3])
            guard ["+", "="].contains(fields[0]), fields[1] == interface,
                fields[2] == "IPv4", foundInstance == instance,
                fields[4] == serviceType, fields[5] == "local"
            else { throw Failure.unrelatedResponse }
            if fields[0] == "+" {
                guard fields.count == 6 else { throw Failure.unrelatedResponse }
                continue
            }
            guard fields.count == 10, fields[7] == address, let port = Int(fields[8]), port > 0,
                port < 65536
            else { throw Failure.unrelatedResponse }
            var tail = fields[9][...]
            var txt: [String: String] = [:]
            while !tail.isEmpty {
                guard tail.first == "\"" else { throw Failure.unrelatedResponse }
                tail.removeFirst()
                var raw = ""
                var closed = false
                while let character = tail.first {
                    tail.removeFirst()
                    if character == "\"" {
                        closed = true
                        break
                    }
                    raw.append(character)
                    if character == "\\" {
                        guard let escaped = tail.first else { throw Failure.unrelatedResponse }
                        raw.append(escaped)
                        tail.removeFirst()
                    }
                }
                guard closed else { throw Failure.unrelatedResponse }
                let value = try presentationName(raw)
                let pair = value.split(
                    separator: "=",
                    maxSplits: 1,
                    omittingEmptySubsequences: false
                )
                guard pair.count == 2, !pair[0].isEmpty, txt[String(pair[0])] == nil,
                    !value.utf8.contains(where: { [0, 10, 13].contains($0) })
                else { throw Failure.unrelatedResponse }
                txt[String(pair[0])] = String(pair[1])
                if !tail.isEmpty {
                    guard tail.first == " " || tail.first == "\t" else {
                        throw Failure.unrelatedResponse
                    }
                    while tail.first == " " || tail.first == "\t" { tail.removeFirst() }
                }
            }
            resolved.append(
                AvahiService(
                    instance: foundInstance,
                    host: try presentationName(fields[6]),
                    address: fields[7],
                    interface: fields[1],
                    port: port,
                    txt: txt
                )
            )
        }
        guard resolved.count == 1 else { throw Failure.missingOrDuplicatedTarget }
        return resolved[0]
    }

}
