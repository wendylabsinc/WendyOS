import Foundation

struct RecordingProducerReceipt: Decodable {
    struct Observation: Decodable {
        let id, state, error: String
    }

    let app, id: String
    let envelope: Data
    let acks: [String]
    let observations: [Observation]

    func verify(app expectedApp: String, id expectedID: String, states: [String]) throws {
        guard app == expectedApp, id == expectedID, !envelope.isEmpty else {
            throw RecordingVerificationError("Unexpected producer, record ID or empty envelope")
        }
        guard acks == states, observations.map(\.state) == states else {
            throw RecordingVerificationError("Unexpected acknowledgement sequence for \(expectedID)")
        }
        for ack in observations {
            guard ack.id == expectedID else {
                throw RecordingVerificationError("Acknowledgement for \(ack.id), expected \(expectedID)")
            }
            if ack.state == "REJECTED" {
                guard ack.error.contains("ID already used with different content") else {
                    throw RecordingVerificationError("Unexpected conflicting-ID rejection: \(ack.error)")
                }
            } else if !ack.error.isEmpty {
                throw RecordingVerificationError("Unexpected error on \(ack.state): \(ack.error)")
            }
        }
    }
}
