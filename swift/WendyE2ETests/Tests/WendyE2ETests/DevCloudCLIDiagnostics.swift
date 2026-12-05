#if os(Linux) || os(macOS)
    import Foundation

    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    /// Privacy-checked, bounded diagnostics for failed disposable Dev CLI calls.
    enum DevCloudCLIDiagnostics {
        struct Record: Encodable, Equatable {
            let command: [String]
            let exit: Int
            let stdoutBytes: Int
            let stderrBytes: Int
            let withheldForPrivacy: Bool
            let stdout: String?
            let stderr: String?
            let stdoutTruncated: Bool?
            let stderrTruncated: Bool?

            private enum CodingKeys: String, CodingKey {
                case command, exit, stdoutBytes, stderrBytes, withheldForPrivacy
                case stdout, stderr, stdoutTruncated, stderrTruncated
            }

            func encode(to encoder: any Encoder) throws {
                var container = encoder.container(keyedBy: CodingKeys.self)
                try container.encode(command, forKey: .command)
                try container.encode(exit, forKey: .exit)
                try container.encode(stdoutBytes, forKey: .stdoutBytes)
                try container.encode(stderrBytes, forKey: .stderrBytes)
                try container.encode(withheldForPrivacy, forKey: .withheldForPrivacy)
                try container.encodeIfPresent(stdout, forKey: .stdout)
                try container.encodeIfPresent(stderr, forKey: .stderr)
                try container.encodeIfPresent(stdoutTruncated, forKey: .stdoutTruncated)
                try container.encodeIfPresent(stderrTruncated, forKey: .stderrTruncated)
            }
        }

        private static let limit = 8_192
        private static let sensitivePatterns = [
            #"-----BEGIN (?:[A-Z0-9 ]*PRIVATE KEY|CERTIFICATE)-----"#,
            #"eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}"#,
        ]

        static func record(
            command: [String],
            exit: Int,
            stdout: String,
            stderr: String,
            secrets: [String]
        ) -> Record {
            let streams = [Data(stdout.utf8), Data(stderr.utf8)]
            var checked = streams
            var joined = streams[0]
            joined.append(streams[1])
            checked.append(joined)

            var candidates = Set<Data>()
            for secret in secrets {
                guard !secret.isEmpty else { continue }
                candidates.insert(Data(secret.utf8))
                candidates.insert(Data(asciiJSONEscaped(secret).utf8))
                for line in secret.components(separatedBy: .newlines)
                where line.utf8.count >= 32 {
                    candidates.insert(Data(line.utf8))
                }
            }

            let containsSecret = checked.contains { output in
                candidates.contains { output.range(of: $0) != nil }
            }
            let containsSensitivePattern = checked.contains { output in
                let text = String(decoding: output, as: UTF8.self)
                return sensitivePatterns.contains { pattern in
                    guard let regex = try? NSRegularExpression(pattern: pattern) else {
                        return false
                    }
                    let range = NSRange(text.startIndex..., in: text)
                    return regex.firstMatch(in: text, range: range) != nil
                }
            }
            let withheld = containsSecret || containsSensitivePattern
            guard !withheld else {
                return Record(
                    command: command,
                    exit: exit,
                    stdoutBytes: streams[0].count,
                    stderrBytes: streams[1].count,
                    withheldForPrivacy: true,
                    stdout: nil,
                    stderr: nil,
                    stdoutTruncated: nil,
                    stderrTruncated: nil
                )
            }

            let stdoutPrefix = prefix(streams[0])
            let stderrPrefix = prefix(streams[1])
            return Record(
                command: command,
                exit: exit,
                stdoutBytes: streams[0].count,
                stderrBytes: streams[1].count,
                withheldForPrivacy: false,
                stdout: stdoutPrefix.text,
                stderr: stderrPrefix.text,
                stdoutTruncated: stdoutPrefix.truncated,
                stderrTruncated: stderrPrefix.truncated
            )
        }

        static func write(_ records: [Record], to destination: URL) throws {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            var data = try encoder.encode(records)
            data.append(0x0a)
            let temporary = destination.deletingLastPathComponent().appendingPathComponent(
                ".\(destination.lastPathComponent).\(UUID().uuidString).next"
            )
            let descriptor = openPrivateFile(temporary.path)
            guard descriptor >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            var renamed = false
            defer {
                _ = close(descriptor)
                if !renamed { _ = unlink(temporary.path) }
            }

            try data.withUnsafeBytes { buffer in
                guard let base = buffer.baseAddress else { return }
                var offset = 0
                while offset < buffer.count {
                    let count = writeFile(
                        descriptor,
                        base.advanced(by: offset),
                        buffer.count - offset
                    )
                    if count < 0 && errno == EINTR { continue }
                    guard count > 0 else {
                        throw POSIXError(.init(rawValue: errno) ?? .EIO)
                    }
                    offset += count
                }
            }
            guard fsync(descriptor) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            guard rename(temporary.path, destination.path) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            renamed = true
        }

        private static func prefix(_ data: Data) -> (text: String, truncated: Bool) {
            var end = min(data.count, limit)
            while end > 0,
                String(data: data.prefix(end), encoding: .utf8) == nil
            {
                end -= 1
            }
            return (
                String(data: data.prefix(end), encoding: .utf8) ?? "",
                data.count > limit
            )
        }

        /// Match Python's json.dumps string escaping, including non-ASCII scalars.
        private static func asciiJSONEscaped(_ value: String) -> String {
            var result = ""
            for scalar in value.unicodeScalars {
                switch scalar.value {
                case 0x08: result += #"\b"#
                case 0x09: result += #"\t"#
                case 0x0a: result += #"\n"#
                case 0x0c: result += #"\f"#
                case 0x0d: result += #"\r"#
                case 0x22: result += #"\""#
                case 0x5c: result += #"\\"#
                case 0x00...0x1f:
                    result += String(format: #"\u%04x"#, scalar.value)
                case 0x20...0x7e:
                    result.unicodeScalars.append(scalar)
                case 0x7f...0xffff:
                    result += String(format: #"\u%04x"#, scalar.value)
                default:
                    let value = scalar.value - 0x10000
                    let high = 0xd800 + (value >> 10)
                    let low = 0xdc00 + (value & 0x3ff)
                    result += String(format: #"\u%04x\u%04x"#, high, low)
                }
            }
            return result
        }

        private static func openPrivateFile(_ path: String) -> Int32 {
            #if os(Linux)
                Glibc.open(path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0o600)
            #else
                Darwin.open(path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0o600)
            #endif
        }

        private static func writeFile(
            _ descriptor: Int32,
            _ bytes: UnsafeRawPointer,
            _ count: Int
        )
            -> Int
        {
            #if os(Linux)
                Glibc.write(descriptor, bytes, count)
            #else
                Darwin.write(descriptor, bytes, count)
            #endif
        }
    }
#endif
