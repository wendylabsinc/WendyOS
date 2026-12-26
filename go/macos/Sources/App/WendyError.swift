import Foundation

// Explicit values match internal/shared/failure. Unknown future values are safe.
enum FailureCode: Int32, Sendable {
    case unknown = 0, authenticationRequired = 1, credentialsExpired = 2
    case accountMismatch = 3, accessDenied = 4, identityMismatch = 5
    case secureConnectionRejected = 6, networkUnavailable = 7, localNetworkDenied = 8
    case agentUpdateRequired = 9, storageFull = 10, portInUse = 11, serviceBusy = 12, cancelled = 13
}
enum FailureRemedy: Int32, Sendable {
    case none = 0, retry = 1, signIn = 2, chooseAccount = 3, openNetworkSettings = 4
    case checkClock = 5, updateAgent = 6, reviewIdentity = 7, freeStorage = 8, choosePort = 9, wait = 10
}
struct WendyError: LocalizedError, Sendable, Equatable, ExpressibleByStringLiteral {
    let message: String
    var canForgetIdentity = false
    var code: FailureCode = .unknown
    var remedy: FailureRemedy = .none
    var errorDescription: String? { message }

    init(message: String, canForgetIdentity: Bool = false, code: FailureCode = .unknown, remedy: FailureRemedy = .none) {
        self.message = message; self.canForgetIdentity = canForgetIdentity
        self.code = code; self.remedy = remedy
    }
    init(_ error: Error) {
        self = error as? WendyError ?? WendyError(message: error.localizedDescription)
    }
    init(stringLiteral value: String) { self.init(message: value) }
    init(message: String, code: Int32, remedy: Int32, canForgetIdentity: Bool = false) {
        self.init(message: message, canForgetIdentity: canForgetIdentity,
                  code: FailureCode(rawValue: code) ?? .unknown,
                  remedy: FailureRemedy(rawValue: remedy) ?? .none)
    }
}
