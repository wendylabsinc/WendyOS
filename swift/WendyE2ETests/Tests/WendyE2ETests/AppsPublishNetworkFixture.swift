import Foundation
import WendyE2ETesting

#if os(macOS) || os(Linux)
    /// Passive macOS TCP counters for one owned command. No interception, transport
    /// changes or inferred upload success; the operator spec checks real bulk rows.
    enum AppsPublishNetworkFixture {
        enum Failure: Error { case unsupportedSession, invalidCSV, unavailableReceipt }

        struct CaptureFailure: Error {
            let primary: any Error
            let secondary: [any Error]
        }

        struct Observation: Sendable {
            let exit: WendyE2EProcessExit
            let stdout: String
            let stderr: String
        }

        struct Sample: Codable, Sendable {
            /// Nettop's observation clock, relative to the first TCP row, not pipe arrival time.
            let seconds: Double?
            let fields: [String]
        }

        struct Transfer: Codable, Sendable {
            let connection: String
            let activeSeconds: Double
            let bulkBytes: UInt64
            let bulkSamples: Int
        }

        struct Timeline: Codable, Sendable {
            let cliPID: Int32
            let cliExit: Int32?
            let timedOut: Bool?
            let signal: Int32?
            let observerSourceSHA256: String
            let seconds: Double
            let utc: String
            let observerErrors: [String]
            let samples: [Sample]
            let transfers: [Transfer]
            let scope: String
            let sampleClock: String
        }

        static func observe(
            _ cli: WendyE2ESession,
            executable: String,
            arguments: [String],
            timeoutSeconds: Int,
            observerExecutable: String = "/usr/bin/nettop"
        ) async throws -> Observation {
            #if os(macOS)
                guard cli.machine.isLocal, (1...600).contains(timeoutSeconds) else {
                    throw Failure.unsupportedSession
                }
                let source = URL(fileURLWithPath: #filePath)
                let sourceDigest = try AppsFixtureFiles.withDirectory(
                    cli,
                    path: source.deletingLastPathComponent().path
                ) {
                    try AppsOCIFixture.digest($0, path: source.lastPathComponent).digest
                }
                let start = ContinuousClock.now
                return try await cli.withProcess(
                    executable: executable,
                    arguments: arguments,
                    timeoutSeconds: Double(timeoutSeconds),
                    transcriptLimit: 2 * 1_048_576
                ) { command in
                    try await command.closeStdin()
                    var receipt: WendyE2EProcessExit?
                    var primary: (any Error)?
                    var secondary: [any Error] = []
                    var rows: [[String]] = []
                    var observerErrors: [String] = []
                    var bytes = 0
                    do {
                        while receipt == nil {
                            // This polls an existing native-owned receipt. It neither creates
                            // another watchdog nor changes the publisher's deadline or exit.
                            do {
                                receipt = try await command.wait(deadline: .now)
                            } catch WendyE2ELiveProcessError.deadlineExceeded(operation: "wait") {}
                            if receipt != nil { break }
                            do {
                                // Finite logging exits normally and flushes nettop's pipe buffer.
                                // Retain original row clocks and cumulative per-connection counts
                                // across batches; total command time never establishes a transfer.
                                let batch = try await cli.withProcess(
                                    executable: observerExecutable,
                                    arguments: [
                                        "-m", "tcp", "-n", "-x", "-J", "bytes_out", "-p",
                                        String(await command.pid), "-L", "4", "-s", "1",
                                    ],
                                    timeoutSeconds: 5,
                                    transcriptLimit: 1_048_576
                                ) { observer in
                                    try await observer.closeStdin()
                                    let status = try await observer.wait(
                                        deadline: .now.advanced(by: .seconds(8))
                                    )
                                    let raw = String(
                                        decoding: try await observer.stdoutSnapshot(),
                                        as: UTF8.self
                                    )
                                    let errors = String(
                                        decoding: try await observer.stderrSnapshot(),
                                        as: UTF8.self
                                    )
                                    .split(whereSeparator: \.isNewline).map(String.init)
                                    return (status, raw, errors)
                                }
                                observerErrors += batch.2
                                guard batch.0.isSuccess else {
                                    observerErrors.append(
                                        "Native nettop batch failed; inspect its recorded status and streams"
                                    )
                                    break
                                }
                                bytes += batch.1.utf8.count
                                guard bytes <= 2 * 1_048_576 else {
                                    observerErrors.append(
                                        "Native nettop observation exceeded its bounded capture budget"
                                    )
                                    break
                                }
                                rows += try parseCSV(batch.1)
                            } catch is CancellationError { throw CancellationError() } catch {
                                observerErrors.append(
                                    "Native nettop collection failed; inspect the owned command recordings"
                                )
                                break
                            }
                        }
                        // A telemetry failure must not change the ordinary command's outcome.
                        if receipt == nil {
                            receipt = try await command.wait(
                                deadline: start.advanced(by: .seconds(timeoutSeconds + 8))
                            )
                        }
                    } catch { primary = error }
                    if primary != nil {
                        do { try await command.cleanup() } catch { secondary.append(error) }
                    }
                    var observation: Observation?
                    do {
                        let stdout = String(
                            decoding: try await command.stdoutSnapshot(),
                            as: UTF8.self
                        )
                        var stderr = String(
                            decoding: try await command.stderrSnapshot(),
                            as: UTF8.self
                        )
                        if receipt?.timedOut == true {
                            if !stderr.isEmpty && !stderr.hasSuffix("\n") { stderr += "\n" }
                            stderr += "E2E command timed out after \(timeoutSeconds) seconds\n"
                        }
                        let measured = measure(rows)
                        let elapsed = start.duration(to: .now).components
                        let timeline = Timeline(
                            cliPID: await command.pid,
                            cliExit: receipt.map {
                                $0.timedOut ? 124 : ($0.signal == 0 ? $0.code : 128 + $0.signal)
                            },
                            timedOut: receipt?.timedOut,
                            signal: receipt?.signal,
                            observerSourceSHA256: sourceDigest,
                            seconds: Double(elapsed.seconds) + Double(elapsed.attoseconds) / 1e18,
                            utc: ISO8601DateFormatter().string(from: Date()),
                            observerErrors: observerErrors,
                            samples: measured.samples,
                            transfers: measured.transfers,
                            scope: "owned process TCP counters; TLS payload is not inspected",
                            sampleClock: "nettop per-row observation time"
                        )
                        let data = try JSONEncoder().encode(timeline)
                        try AppsFixtureFiles.withRoot(cli) { files in
                            try files.writeFile(to: "publish-network.json", limit: 8 * 1_048_576) {
                                try $0.write(contentsOf: data)
                            }
                        }
                        if let receipt {
                            observation = Observation(exit: receipt, stdout: stdout, stderr: stderr)
                        }
                    } catch { secondary.append(error) }
                    if let primary {
                        if secondary.isEmpty { throw primary }
                        throw CaptureFailure(primary: primary, secondary: secondary)
                    }
                    if let first = secondary.first {
                        if secondary.count == 1 { throw first }
                        throw CaptureFailure(
                            primary: first,
                            secondary: Array(secondary.dropFirst())
                        )
                    }
                    guard let observation else { throw Failure.unavailableReceipt }
                    return observation
                }
            #else
                throw Failure.unsupportedSession
            #endif
        }

        /// CSV quoting is decoded before selecting columns; endpoints never become commands.
        static func parseCSV(_ text: String) throws -> [[String]] {
            var rows: [[String]] = []
            var row: [String] = []
            var field = ""
            var quoted = false
            var iterator = text.makeIterator()
            var pending: Character?
            while let character = pending ?? iterator.next() {
                pending = nil
                if character == "\"" {
                    if quoted {
                        let next = iterator.next()
                        if next == "\"" {
                            field.append("\"")
                        } else {
                            quoted = false
                            pending = next
                        }
                    } else {
                        guard field.isEmpty else { throw Failure.invalidCSV }
                        quoted = true
                    }
                } else if character == "," && !quoted {
                    row.append(field)
                    field = ""
                } else if (character == "\n" || character == "\r\n") && !quoted {
                    row.append(field)
                    field = ""
                    rows.append(row)
                    row = []
                } else {
                    field.append(character)
                }
            }
            guard !quoted else { throw Failure.invalidCSV }
            if !field.isEmpty || !row.isEmpty {
                row.append(field)
                rows.append(row)
            }
            return rows
        }

        static func measure(_ rows: [[String]]) -> (samples: [Sample], transfers: [Transfer]) {
            var column: Int?
            var origin: Double?
            var previousClock: Double?
            var dayOffset = 0.0
            var connections: [String: [(Double, UInt64)]] = [:]
            var samples: [Sample] = []
            for fields in rows {
                if let index = fields.firstIndex(of: "bytes_out") { column = index }
                guard let column, fields.count > column,
                    let label = fields.map({ $0.trimmingCharacters(in: .whitespaces) }).first(
                        where: {
                            $0.hasPrefix("tcp4 ") || $0.hasPrefix("tcp6 ")
                        }),
                    let count = UInt64(fields[column].trimmingCharacters(in: .whitespaces)),
                    let clock = fields.first.flatMap(clockSeconds)
                else {
                    samples.append(Sample(seconds: nil, fields: fields))
                    continue
                }
                if let previousClock, clock + dayOffset < previousClock - 43_200 {
                    dayOffset += 86_400
                }
                let current = clock + dayOffset
                previousClock = current
                if origin == nil { origin = current }
                let relative = current - (origin ?? current)
                samples.append(Sample(seconds: relative, fields: fields))
                connections[label, default: []].append((relative, count))
            }
            var transfers: [Transfer] = []
            for (label, values) in connections {
                var previous: UInt64 = 0
                var bulk: [(Double, UInt64)] = []
                for (seconds, count) in values {
                    if count >= previous, count - previous >= 256 * 1024 {
                        bulk.append((seconds, count - previous))
                    }
                    previous = count
                }
                if let first = bulk.first, let last = bulk.last, bulk.count >= 2 {
                    transfers.append(
                        Transfer(
                            connection: label,
                            activeSeconds: last.0 - first.0,
                            bulkBytes: bulk.reduce(0) { $0 + $1.1 },
                            bulkSamples: bulk.count
                        )
                    )
                }
            }
            return (samples, transfers.sorted { $0.connection < $1.connection })
        }

        private static func clockSeconds(_ value: String) -> Double? {
            let parts = value.split(separator: ":", omittingEmptySubsequences: false)
            guard parts.count == 3, let hours = Int(parts[0]), (0..<24).contains(hours),
                let minutes = Int(parts[1]), (0..<60).contains(minutes),
                let seconds = Double(parts[2]), (0..<60).contains(seconds)
            else { return nil }
            return Double(hours * 3600 + minutes * 60) + seconds
        }
    }

#endif
