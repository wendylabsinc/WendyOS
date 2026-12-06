import Foundation
import Testing

struct TelemetryServingControls {
    #if os(macOS) || os(Linux)
        @Test func validatesTheHTTPResponseBeforeCorrelatingTheStream() throws {
            let item: [String: Any] = [
                "app": "sample", "instance": "f24a5910-1b68-4f71-9cb1-4d02f58b225f",
                "version": "1.0.0", "nonce": "abc", "requests": 4, "burstBytesPerStream": 0,
                "elapsedNs": 7, "ordinal": 1, "traceId": String(repeating: "a", count: 32),
                "spanId": String(repeating: "b", count: 16),
                "digest": "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
            ]
            func check(_ changes: [String: Any], previous: [TelemetryStreamSignals.Digest] = []) throws -> TelemetryStreamSignals.Digest {
                let bytes = try JSONSerialization.data(withJSONObject: item.merging(changes) { _, rhs in rhs })
                return try TelemetryDigestRequest.validate(
                    bytes, app: "sample", instance: "f24a5910-1b68-4f71-9cb1-4d02f58b225f",
                    nonce: "abc", previous: previous
                )
            }
            let original = try check([:])
            let invalid: [[String: Any]] = [
                ["nonce": "other"], ["digest": "wrong"], ["instance": "other"], ["app": "other"],
                ["elapsedNs": 0], ["elapsedNs": true], ["requests": 1.5], ["version": "2.0.0"],
                ["traceId": String(repeating: "0", count: 32)], ["spanId": "1234"], ["ordinal": 2],
            ]
            for change in invalid {
                #expect(throws: (any Error).self) { try check(change) }
            }
            for change in [["traceId": String(repeating: "c", count: 32)], ["spanId": String(repeating: "d", count: 16)]] {
                var fields: [String: Any] = change
                fields["ordinal"] = 2
                #expect(throws: (any Error).self) { try check(fields, previous: [original]) }
            }
        }
    #endif

    @Test func waitsForAllThreeSubscriptionMessagesAfterEachObserverStarts() throws {
        let logs = Data("{\"msg\":\"StreamLogs client connected\"}\n".utf8)
        let metrics = Data("{\"msg\":\"StreamMetrics client connected\"}\n".utf8)
        let traces = Data("{\"msg\":\"StreamTraces client connected\"}".utf8)
        #expect(try !TelemetrySubscriptions.connected(logs + metrics + logs))
        #expect(try !TelemetrySubscriptions.connected(logs + metrics + traces))
        #expect(try TelemetrySubscriptions.connected(logs + metrics + traces + [10]))
    }

    @Test func requiresEachInjectedSettingOnceForTheCorrectApplicationAndPort() throws {
        let entries = [
            "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:12345",
            "OTEL_EXPORTER_OTLP_PROTOCOL=grpc",
            "OTEL_SERVICE_NAME=selected_web",
            "OTEL_RESOURCE_ATTRIBUTES=wendy.app.name=selected",
        ]
        try TelemetryServingApps.verifyInjection(entries + ["OTHER=x"], app: "selected", receiver: 12345)
        for i in entries.indices {
            var missing = entries
            missing.remove(at: i)
            for invalid in [missing, entries + [entries[i]], missing + [entries[i] + "-wrong"]] {
                #expect(throws: TelemetryStreamSignals.Invalid.self) {
                    try TelemetryServingApps.verifyInjection(invalid, app: "selected", receiver: 12345)
                }
            }
        }
    }

    @Test func taskTableAcceptsNeighborsAndRejectsDuplicateOrStoppedTasks() throws {
        let header = "TASK PID STATUS\n"
        let row = "selected_web 123 RUNNING\n"
        let tasks = try TelemetryServingApps.runningTasks(header + row + "other 456 RUNNING\n")
        #expect(tasks == ["selected_web": 123, "other": 456])
        for bad in ["bad header", header + row + row, header + row + "other 0 RUNNING", header + row + "other 456 STOPPED"] {
            #expect(throws: TelemetryStreamSignals.Invalid.self) { try TelemetryServingApps.runningTasks(bad) }
        }
    }
}
