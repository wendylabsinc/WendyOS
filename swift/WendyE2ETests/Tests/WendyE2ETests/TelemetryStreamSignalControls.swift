import Foundation
import Testing

@Suite struct TelemetryStreamSignalControls {
    private let app = "selected"
    private func digest(_ nonce: String, elapsed: Int64 = 1) -> TelemetryStreamSignals.Digest {
        .init(
            app: app,
            instance: "instance",
            version: "1.0.0",
            nonce: nonce,
            digest: "digest",
            traceId: "trace-" + nonce,
            spanId: "span-" + nonce,
            requests: 1,
            burstBytesPerStream: 0,
            ordinal: 1,
            elapsedNs: elapsed
        )
    }

    private func replay(_ nonce: String, service: String = "selected_web") throws -> Data {
        try JSONSerialization.data(withJSONObject: [
            "service": service, "severity": "INFO", "body": "computed digest " + nonce,
            "attributes": ["request.nonce": nonce], "timestamp": "2026-11-30T12:00:00Z",
        ]) + [10]
    }

    @Test func finiteReplayRequiresTheTwoLatestLogsInOrder() throws {
        let responses = ["one", "two", "three"].map { digest($0) }
        let a = try replay("two")
        let b = try replay("three")
        try TelemetryStreamSignals.verifyReplay(a + b, app: app, responses: responses)
        for wrong in [b + a, a, a + b + a, a + (try replay("three", service: "peer_web"))] {
            #expect(throws: TelemetryStreamSignals.Invalid.self) {
                try TelemetryStreamSignals.verifyReplay(wrong, app: app, responses: responses)
            }
        }
    }

    @Test func filteredStreamExcludesPeerIdentitiesAnywhereInARow() throws {
        let clean = try replay("selected")
        let peer = digest("peer-nonce")
        try TelemetryStreamSignals.excludePeer(
            clean,
            app: "peer-app",
            instance: "peer-instance",
            responses: [peer]
        )
        for leak in ["peer-app", "peer-instance", peer.nonce, peer.traceId, peer.spanId] {
            let nested = try JSONSerialization.data(withJSONObject: [
                "unknown": [["value": "leaked " + leak]]
            ])
            #expect(throws: TelemetryStreamSignals.Invalid.self) {
                try TelemetryStreamSignals.excludePeer(
                    clean + nested + [10],
                    app: "peer-app",
                    instance: "peer-instance",
                    responses: [peer]
                )
            }
        }
    }

    @Test func requiresEverySDKSignalAndRejectsIncorrectCompleteRecords() throws {
        let responses = [digest("one", elapsed: 2), digest("two", elapsed: 4)]
        let service = app + "_web"
        let resource = ["service.name": service, "wendy.app.name": app, "service.instance.id": "instance",
                        "telemetry.sdk.version": "1.45.2"]
        let timestamp = "2026-11-30T12:00:00Z"
        var rows: [[String: Any]] = []
        for (index, response) in responses.enumerated() {
            let count = index + 1
            let signals: [[String: Any]] = [
                ["type": "log", "attributes": ["request.nonce": response.nonce], "body": "computed digest " + response.nonce,
                 "severity": "INFO", "severityNumber": 9, "timestampNano": 1],
                ["type": "span", "attributes": ["request.nonce": response.nonce], "traceId": response.traceId,
                 "spanId": response.spanId, "name": "GET /digest", "kind": "SPAN_KIND_SERVER",
                 "status": ["code": "STATUS_CODE_OK"], "startTime": timestamp, "endTime": timestamp,
                 "startTimeNano": 1, "endTimeNano": 1 + response.elapsedNs, "durationMs": Double(response.elapsedNs) / 1e6],
                ["type": "metric", "name": "app.digest.requests", "metricType": "sum", "unit": "{request}", "value": count],
                ["type": "metric", "name": "app.digest.duration", "metricType": "histogram", "unit": "ms",
                 "value": Double(count + 1) / 1e6],
            ]
            rows += signals.map { $0.merging(["resource": resource, "service": service, "timestamp": timestamp]) { first, _ in first } }
        }
        func check(_ input: [[String: Any]]) throws -> Bool {
            var bytes = Data()
            for item in input {
                bytes.append(try JSONSerialization.data(withJSONObject: item))
                bytes.append(10)
            }
            return try TelemetryStreamSignals.correlated(bytes, app: app, instance: "instance", responses: responses, final: false)
        }
        #expect(try check(rows))
        for index in 4..<8 {
            var partial = rows
            partial.remove(at: index)
            #expect(try !check(partial))
        }
        var foreign = resource
        foreign["wendy.app.name"] = "foreign"
        let invalid: [(Int, String, Any)] = [
            (0, "severityNumber", 17), (0, "service", "foreign"), (0, "body", "stale"),
            (1, "traceId", "other"), (1, "spanId", "other"), (1, "parentSpanId", "unexpected"),
            (1, "endTimeNano", 1), (2, "value", 2), (3, "value", "NaN"),
            (6, "metricType", "gauge"), (7, "value", 4e-6), (7, "unit", "s"), (2, "resource", foreign),
        ]
        for (index, field, value) in invalid {
            var changed = rows
            changed[index][field] = value
            #expect(throws: (any Error).self) { try check(changed) }
        }
        #expect(throws: TelemetryStreamSignals.Invalid.self) { try check(rows + [rows[0]]) }
    }

    @Test func checksTheWholeUTCTimestampAndCalendarDate() throws {
        for valid in [
            "2026-12-05T00:01:02.123456789Z", "2026-12-05T00:01:02Z",
            "2000-02-29T23:59:59+00:00", "2024-02-29T00:00:00.1-00:00",
        ] {
            try TelemetryStreamSignals.checkUTC(valid)
        }
        for invalid in [
            "2026-02-30T12:00:00Z", "1900-02-29T12:00:00Z", "2026-04-31T12:00:00Z",
            "2026-12-05T12:00:00Z+00:00", "2026-12-05T12:00:00ZjunkZ",
            "2026-12-05T12:00:00+00:01", "2026-12-05T12:00:00", "2026-12-05T24:00:00Z",
        ] {
            #expect(throws: TelemetryStreamSignals.Invalid.self) { try TelemetryStreamSignals.checkUTC(invalid) }
        }
    }

    @Test func validatesCompleteRowsIncludingUnknownMembers() throws {
        let row = #"{"service":"selected","future":{"description":"literal ,}","values":[7]}}"#
        let valid = Data((row + "\n").utf8)
        #expect(try TelemetryStreamSignals.lines(valid, final: false) == [Data(row.utf8)])
        for invalid in [#"{"service":"selected",}"#, #"{"future":[7,]}"#, #"{"future":truX}"#] {
            let bytes = Data(invalid.utf8)
            #expect(try TelemetryStreamSignals.lines(bytes, final: false).isEmpty)
            #expect(throws: (any Error).self) {
                try TelemetryStreamSignals.lines(bytes + [10], final: false)
            }
        }
    }

    @Test func onlyLiveReadsDeferAnUnterminatedLine() throws {
        let partial = Data("{}\n{\"trailing\":".utf8)
        #expect(try TelemetryStreamSignals.lines(partial, final: false) == [Data("{}".utf8)])
        #expect(throws: TelemetryStreamSignals.Invalid.self) {
            _ = try TelemetryStreamSignals.lines(partial, final: true)
        }
    }
}
