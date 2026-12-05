import Foundation
import Testing

struct RecordingProducerControls {
    private static let states = ["COMMITTED", "DUPLICATE", "REJECTED"]
    private static let reason = "record ID already used with different content"

    private func verify(_ observations: [RecordingProducerReceipt.Observation]) throws {
        let receipt = RecordingProducerReceipt(
            app: "fixture", id: "reading", envelope: Data([1]), acks: Self.states, observations: observations
        )
        try receipt.verify(app: "fixture", id: "reading", states: Self.states)
    }

    @Test func checksEachAcknowledgementAgainstTheSentIDAndExpectedState() throws {
        let valid = Self.states.map {
            RecordingProducerReceipt.Observation(id: "reading", state: $0, error: $0 == "REJECTED" ? Self.reason : "")
        }
        try verify(valid)
        for (index, ack) in valid.enumerated() {
            var changed = valid
            changed[index] = .init(id: "another-reading", state: ack.state, error: ack.error)
            #expect(throws: RecordingVerificationError.self) { try verify(changed) }
            changed[index] = .init(id: ack.id, state: "UNKNOWN", error: ack.error)
            #expect(throws: RecordingVerificationError.self) { try verify(changed) }
            for error in ack.state == "REJECTED" ? ["", "temporarily unavailable"] : ["unexpected error"] {
                changed[index] = .init(id: ack.id, state: ack.state, error: error)
                #expect(throws: RecordingVerificationError.self) { try verify(changed) }
            }
        }
        #expect(throws: RecordingVerificationError.self) { try verify(Array(valid.dropLast())) }
    }

    @Test func projectsOnlySamplesAndPreservesUnknownSampleMetadata() throws {
        let samples: NSDictionary = ["mode": "durable", "extension": ["flag": true, "values": [4, 8]]]
        let example: [String: Any] = ["entitlements": [
            ["type": "episode-write", "streams": ["samples": samples, "notes": [:]]],
        ]]
        let manifest = try ApplicationRecordingFixture.manifest(
            from: JSONSerialization.data(withJSONObject: example), app: "fixture"
        )
        let expected: NSDictionary = ["appId": "fixture", "version": "1.0.0", "entitlements": [
            ["type": "episode-write", "streams": ["samples": samples]],
        ]]
        #expect(try JSONSerialization.jsonObject(with: manifest) as? NSDictionary == expected)
    }

    @Test func refusesMissingSamplesWrongEntitlementAndMultipleGrants() throws {
        let valid: [String: Any] = ["type": "episode-write", "streams": ["samples": [:]]]
        let invalid: [[[String: Any]]] = [
            [["type": "episode-write", "streams": ["notes": [:]]]],
            [["type": "episode-read", "streams": ["samples": [:]]]],
            [valid, valid],
        ]
        for grants in invalid {
            let input = try JSONSerialization.data(withJSONObject: ["entitlements": grants])
            #expect(throws: RecordingVerificationError.self) {
                try ApplicationRecordingFixture.manifest(from: input, app: "fixture")
            }
        }
    }
}
