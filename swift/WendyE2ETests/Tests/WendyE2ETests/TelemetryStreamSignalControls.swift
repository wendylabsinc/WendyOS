import Foundation
import Testing

@Suite struct TelemetryStreamSignalControls {
    private let app = "selected"
    private func digest(_ nonce: String) -> TelemetryStreamSignals.Digest {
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
            elapsedNs: 1
        )
    }

    private func replay(_ nonce: String, service: String = "selected_web") throws -> Data {
        try JSONSerialization.data(withJSONObject: [
            "service": service, "severity": "INFO", "body": "computed digest " + nonce,
            "attributes": ["request.nonce": nonce], "timestamp": "2026-11-30T12:00:00Z",
        ]) + [10]
    }

    @Test func finiteReplayRequiresTheTwoLatestLogsInOrder() throws {
        let responses = ["one", "two", "three"].map(digest)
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

    @Test func onlyLiveReadsDeferAnUnterminatedLine() throws {
        let partial = Data("{}\n{\"trailing\":".utf8)
        #expect(try TelemetryStreamSignals.lines(partial, final: false) == [Data("{}".utf8)])
        #expect(throws: TelemetryStreamSignals.Invalid.self) {
            _ = try TelemetryStreamSignals.lines(partial, final: true)
        }
    }
}
