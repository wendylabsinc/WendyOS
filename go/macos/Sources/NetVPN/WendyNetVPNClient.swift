import Foundation

struct VPNAccount: Identifiable, Sendable {
    let id: String
    let email: String
    let organization: String
    let active: Bool
    let signedIn: Bool

    var title: String { email.isEmpty ? id : email }
}

struct WendyNetVPNClient: Sendable {
    private let requests = DispatchQueue(label: "dev.wendy.vpn.requests", qos: .userInitiated)

    func initialize(worker: String) async throws {
        try await BlockingWork.run(on: requests) {
            try worker.withCString { try VPNHostConfiguration.finish(WDInitialize(UnsafeMutablePointer(mutating: $0))) }
        }
    }

    func accounts() async throws -> [VPNAccount] {
        try await BlockingWork.run(on: requests) {
            guard let result = WDAccountChoices() else { throw WendyError(message: "Couldn’t load Wendy accounts.") }
            defer { WDAccountChoicesFree(result) }
            try VPNHostConfiguration.check(result.pointee.status)
            let string = VPNHostConfiguration.string
            return UnsafeBufferPointer(start: result.pointee.items, count: result.pointee.count).map {
                VPNAccount(id: string($0.context), email: string($0.email),
                           organization: string($0.organization_name), active: $0.active != 0,
                           signedIn: $0.state == WD_ACCOUNT_SIGNED_IN)
            }
        }
    }

    func useAccount(_ id: String) async throws {
        try await BlockingWork.run(on: requests) {
            try id.withCString { try VPNHostConfiguration.finish(WDUseAccount(UnsafeMutablePointer(mutating: $0))) }
        }
    }

    func login() async throws {
        try await BlockingWork.run(on: requests) { try VPNHostConfiguration.finish(WDLogin(0)) }
    }

    func cancelLogin() async throws {
        try await BlockingWork.run(on: requests) { try VPNHostConfiguration.finish(WDCancelLogin()) }
    }

    func start() async throws -> VPNConfiguration {
        try await BlockingWork.run(on: requests) {
            try "auto".withCString {
                try VPNHostConfiguration.read(WDStartVPN(nil, 0, UnsafeMutablePointer(mutating: $0)))
            }
        }
    }

    func stop() async throws {
        try await BlockingWork.run(on: requests, unlessCancelled: false) {
            try VPNHostConfiguration.finish(WDStopVPN())
        }
    }

    func shutdown() async throws {
        try await BlockingWork.run(on: requests, unlessCancelled: false) {
            try VPNHostConfiguration.finish(WDShutdown())
        }
    }

    enum Event: Sendable {
        case loginURL(String), loginDone, loginError(String), vpnError(String)
    }

    func poll() async throws -> [Event] {
        try await BlockingWork.run(on: requests) {
            guard let result = WDPollEvents() else { throw WendyError(message: "Couldn’t read Wendy connection status.") }
            defer { WDEventsFree(result) }
            return UnsafeBufferPointer(start: result.pointee.items, count: result.pointee.count).compactMap {
                let message = VPNHostConfiguration.string($0.text)
                switch $0.kind {
                case WD_EVENT_LOGIN_URL: return .loginURL(message)
                case WD_EVENT_LOGIN_DONE: return .loginDone
                case WD_EVENT_LOGIN_ERROR: return .loginError(message)
                case WD_EVENT_VPN_ERROR: return .vpnError(message)
                default: return nil
                }
            }
        }
    }
}
