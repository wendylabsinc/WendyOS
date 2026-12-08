import Foundation

package struct WendyLiveRequest: Codable {
    package let arguments: [String]
    package let timeoutSeconds: Double
    package let terminationGraceSeconds: Double
    package let controllingTTY: Bool
    package init(
        arguments: [String],
        timeoutSeconds: Double,
        terminationGraceSeconds: Double,
        controllingTTY: Bool
    ) {
        self.arguments = arguments
        self.timeoutSeconds = timeoutSeconds
        self.terminationGraceSeconds = terminationGraceSeconds
        self.controllingTTY = controllingTTY
    }
}

package struct WendyLiveSignal: Codable {
    package let sequence: UInt64
    package let number: Int32
    package init(sequence: UInt64, number: Int32) {
        self.sequence = sequence
        self.number = number
    }
}

package struct WendyLiveSignalReceipt: Codable {
    package let sequence: UInt64
    package let error: Int32
    package init(sequence: UInt64, error: Int32) {
        self.sequence = sequence
        self.error = error
    }
}

package struct WendyLiveFailure: Codable {
    package let operation: String
    package let code: Int32
    package init(operation: String, code: Int32) {
        self.operation = operation
        self.code = code
    }
}
