import Foundation
import WendyE2ETesting

/// The telemetry stream and the independent HTTP response describe the same request.
enum TelemetryStreamSignals {
    struct Invalid: Error, CustomStringConvertible {
        let description: String
        init(_ description: String) { self.description = description }
    }

    struct Digest: Codable {
        let app, instance, version, nonce, digest, traceId, spanId: String
        let requests, burstBytesPerStream, ordinal: Int
        let elapsedNs: Int64
    }

    /// Read the original HTTP receipts and stream bytes after both observers have been reaped.
    static func verifyRecording(_ directory: URL) throws {
        struct Receipt: Decodable {
            struct Ready: Decodable { let app, instance: String }
            let apps: [String]
            let initialHTTP: [Ready]
            let responses: [[Digest]]
        }
        let receipt = try JSONDecoder().decode(
            Receipt.self,
            from: Data(contentsOf: directory.appendingPathComponent("telemetry-receipt.json"))
        )
        guard receipt.apps.count == 2, Set(receipt.apps).count == 2,
            receipt.initialHTTP.map(\.app) == receipt.apps,
            Set(receipt.initialHTTP.map(\.instance)).count == 2,
            receipt.responses.map(\.count) == [3, 2]
        else { throw Invalid("Incomplete two-app receipt") }
        for (index, label) in ["selected", "peer"].enumerated() {
            let app = receipt.apps[index]
            let instance = receipt.initialHTTP[index].instance
            let history = receipt.responses[index]
            guard history.allSatisfy({ $0.app == app && $0.instance == instance }),
                Set(history.map(\.nonce)).count == history.count
            else { throw Invalid("Mismatched HTTP history") }
            let data = try Data(contentsOf: directory.appendingPathComponent(label + ".jsonl"))
            guard
                try correlated(data, app: app, instance: instance, responses: history, final: true)
            else {
                throw Invalid("Partial final stream for " + label)
            }
            let other = 1 - index
            try excludePeer(
                data,
                app: receipt.apps[other],
                instance: receipt.initialHTTP[other].instance,
                responses: receipt.responses[other]
            )
        }
        try verifyReplay(
            Data(contentsOf: directory.appendingPathComponent("replay.jsonl")),
            app: receipt.apps[0],
            responses: receipt.responses[0]
        )
    }

    struct Signal: Decodable {
        struct Resource: Decodable {
            let service, namespace, instance, sdk, app: String?
            enum CodingKeys: String, CodingKey {
                case service = "service.name", namespace = "service.namespace"
                case instance = "service.instance.id", sdk = "telemetry.sdk.version"
                case app = "wendy.app.name"
            }
        }
        struct Attributes: Decodable {
            let nonce: String?
            enum CodingKeys: String, CodingKey { case nonce = "request.nonce" }
        }
        struct Status: Decodable { let code: String? }
        let service: String
        let type, timestamp, severity, body, name, kind, traceId, spanId, parentSpanId: String?
        let startTime, endTime, metricType, unit: String?
        let resource: Resource?
        let attributes: Attributes?
        let status: Status?
        let severityNumber: Int?
        let timestampNano, startTimeNano, endTimeNano: Int64?
        let durationMs, value: Double?
    }

    /// The CLI writes whole newline-delimited documents. Only a live stream can end mid-document.
    static func lines(_ data: Data, final: Bool) throws -> [Data.SubSequence] {
        var lines = data.split(separator: 10, omittingEmptySubsequences: false)
        let tail = lines.popLast()
        guard !final || tail?.isEmpty != false else { throw Invalid("Incomplete final JSON line") }
        for line in lines {
            _ = try WendyFixtureJSON.object(line)
        }
        return lines
    }

    static func checkUTC(_ timestamp: String?) throws {
        // The CLI emits UTC RFC 3339 with optional fractional seconds. A formatter
        // can accept a valid prefix or normalize an impossible calendar date.
        guard let timestamp, let date = timestamp.wholeMatch(
            of: #/([0-9]{4})-([0-9]{2})-([0-9]{2})T(?:[01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](?:\.[0-9]+)?(?:Z|[+-]00:00)/#
        ), let year = Int(date.1), year > 0, let month = Int(date.2), (1...12).contains(month),
            let day = Int(date.3)
        else { throw Invalid("Invalid UTC timestamp") }

        let leap = year.isMultiple(of: 4) && (!year.isMultiple(of: 100) || year.isMultiple(of: 400))
        let days = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
        guard (1...days[month - 1]).contains(day) else { throw Invalid("Invalid UTC calendar date") }
    }

    /// Return false until all four expected series arrive. Invalid complete rows fail immediately.
    static func correlated(
        _ data: Data,
        app: String,
        instance: String,
        responses: [Digest],
        final: Bool
    ) throws -> Bool {
        let service = app + "_web"
        var logs = 0
        var spans = 0
        var counts = 0
        var durations = 0
        for line in try lines(data, final: final) {
            let row = try JSONDecoder().decode(Signal.self, from: line)
            guard let resource = row.resource, row.service == resource.service else {
                throw Invalid("Inconsistent service identity")
            }
            if row.type == "metric",
                row.name == "container.cpu.usage" || row.name == "container.memory.usage"
            {
                guard [app, service].contains(row.service), resource.namespace == "wendy" else {
                    throw Invalid("Foreign Agent container metric")
                }
                continue
            }
            guard row.service == service, resource.app == app, resource.instance == instance,
                resource.sdk == "1.45.2"
            else { throw Invalid("Foreign SDK resource") }
            switch row.type {
            case "log":
                guard logs < responses.count, let nonce = row.attributes?.nonce,
                    nonce == responses[logs].nonce,
                    row.body == "computed digest " + nonce, row.severity == "INFO",
                    row.severityNumber == 9,
                    let stamp = row.timestampNano, stamp > 0
                else { throw Invalid("Wrong or duplicate request log") }
                try checkUTC(row.timestamp)
                logs += 1
            case "span":
                guard spans < responses.count else { throw Invalid("Extra request span") }
                let response = responses[spans]
                guard row.attributes?.nonce == response.nonce, row.name == "GET /digest",
                    row.kind == "SPAN_KIND_SERVER",
                    row.status?.code == "STATUS_CODE_OK", row.parentSpanId?.isEmpty != false,
                    row.traceId == response.traceId, row.spanId == response.spanId,
                    let start = row.startTimeNano, let end = row.endTimeNano
                else { throw Invalid("Wrong SDK server span") }
                let elapsed = end.subtractingReportingOverflow(start)
                guard !elapsed.overflow, elapsed.partialValue >= response.elapsedNs,
                    row.durationMs == Double(elapsed.partialValue) / 1e6
                else { throw Invalid("Invalid span duration") }
                try checkUTC(row.startTime)
                try checkUTC(row.endTime)
                spans += 1
            case "metric":
                try checkUTC(row.timestamp)
                guard let value = row.value, value.isFinite else {
                    throw Invalid("Invalid SDK metric value")
                }
                switch row.name {
                case "app.digest.requests":
                    counts += 1
                    guard counts <= responses.count, row.metricType == "sum",
                        row.unit == "{request}", value == Double(counts)
                    else { throw Invalid("Wrong cumulative request count") }
                case "app.digest.duration":
                    durations += 1
                    guard durations <= responses.count, row.metricType == "histogram",
                        row.unit == "ms"
                    else { throw Invalid("Wrong duration instrument") }
                    let mean =
                        responses.prefix(durations).reduce(0.0) { $0 + Double($1.elapsedNs) }
                        / (Double(durations) * 1e6)
                    guard abs(value - mean) <= 1e-12 * max(abs(value), abs(mean)) else {
                        throw Invalid("Wrong cumulative request duration")
                    }
                default: throw Invalid("Unexpected SDK instrument")
                }
            default: throw Invalid("Unexpected telemetry signal")
            }
        }
        return [logs, spans, counts, durations].allSatisfy { $0 == responses.count }
    }

    static func excludePeer(_ data: Data, app: String, instance: String, responses: [Digest]) throws
    {
        let markers = [app, instance] + responses.flatMap { [$0.nonce, $0.traceId, $0.spanId] }
        for line in try lines(data, final: true) {
            let object = try JSONSerialization.jsonObject(with: line)
            let canonical = String(
                decoding: try JSONSerialization.data(withJSONObject: object),
                as: UTF8.self
            )
            guard !markers.contains(where: { canonical.contains($0) }) else {
                throw Invalid("Peer identity in filtered stream")
            }
        }
    }

    static func verifyReplay(_ data: Data, app: String, responses: [Digest]) throws {
        let lines = try lines(data, final: true)
        guard lines.count == 2, responses.count >= 2 else {
            throw Invalid("Wrong finite replay length")
        }
        for (line, response) in zip(lines, responses.suffix(2)) {
            let row = try JSONDecoder().decode(Signal.self, from: line)
            guard row.service == app + "_web", row.severity == "INFO",
                row.body == "computed digest " + response.nonce,
                row.attributes?.nonce == response.nonce
            else { throw Invalid("Wrong finite replay row") }
            try checkUTC(row.timestamp)
        }
    }
}
