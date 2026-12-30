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

// C calls stay off the UI thread. Every operation has a concrete signature;
// returned allocations are copied to Swift values before their typed destructor.
final class GoClient: Sendable {
    static let shared = GoClient()
    private let requests = DispatchQueue(label: "dev.wendy.desktop.requests", qos: .userInitiated)
    private let appRequests = DispatchQueue(label: "dev.wendy.desktop.apps", qos: .userInitiated, attributes: .concurrent)
    private let accountReads = DispatchQueue(label: "dev.wendy.desktop.accounts", qos: .userInitiated)
    private let discoveryReads = DispatchQueue(label: "dev.wendy.desktop.discovery", qos: .utility)
    private let connections = DispatchQueue(label: "dev.wendy.desktop.connections", qos: .userInitiated)
    private let events = DispatchQueue(label: "dev.wendy.desktop.events", qos: .userInitiated)
    private let mobileLifecycle = DispatchQueue(label: "dev.wendy.mobile.lifecycle", qos: .userInitiated)

    func perform<T: Sendable>(unlessCancelled: Bool = true, _ work: @escaping @Sendable () throws -> T) async throws -> T {
        try await BlockingWork.run(on: requests, unlessCancelled: unlessCancelled, work)
    }
    static func check(_ status: WDStatus) throws {
        if let message = status.message {
            throw WendyError(message: String(cString: message), code: status.error_code, remedy: status.remedy, canForgetIdentity: status.can_forget_identity != 0)
        }
    }
    static func finish(_ pointer: UnsafeMutablePointer<WDStatus>?) throws {
        guard let pointer else { throw WendyError(message: "Missing Go status.") }
        defer { WDStatusFree(pointer) }
        try check(pointer.pointee)
    }
    static func string(_ pointer: UnsafeMutablePointer<CChar>?) -> String {
        pointer.map { String(cString: $0) } ?? ""
    }
    private static func optionalString(_ pointer: UnsafeMutablePointer<CChar>?) -> String? {
        let value = string(pointer)
        return value.isEmpty ? nil : value
    }
    static func withCString<T>(_ value: String, _ body: (UnsafeMutablePointer<CChar>) throws -> T) rethrows -> T {
        try value.withCString { try body(UnsafeMutablePointer(mutating: $0)) }
    }

    func account() async throws -> CloudAccount {
        try await BlockingWork.run(on: accountReads) {
            guard let pointer = WDAccount() else { throw WendyError(message: "Missing account result.") }
            defer { WDAccountFree(pointer) }
            try Self.check(pointer.pointee.status)
            return CloudAccount(state: pointer.pointee.state, context: Self.string(pointer.pointee.context), cloud: Self.string(pointer.pointee.cloud), email: Self.string(pointer.pointee.email))
        }
    }

    func accounts() async throws -> [SavedAccount] {
        try await BlockingWork.run(on: accountReads) {
            guard let p = WDAccounts() else { throw WendyError(message: "Missing accounts result.") }
            defer { WDAccountsFree(p) }
            try Self.check(p.pointee.status)
            return UnsafeBufferPointer(start: p.pointee.items, count: p.pointee.count).map {
                SavedAccount(account: CloudAccount(state: $0.state, context: Self.string($0.context), cloud: Self.string($0.cloud), email: Self.string($0.email)), active: $0.active != 0, organizationID: Self.string($0.organization_id), organizationName: Self.string($0.organization_name))
            }
        }
    }

    #if os(iOS)
        func initializeMobile(directory override: URL? = nil) async throws {
            try await perform {
                let directory: URL
                if let override {
                    directory = override
                } else {
                    let legacy = try FileManager.default.url(
                        for: .applicationSupportDirectory, in: .userDomainMask,
                        appropriateFor: nil, create: true
                    ).appendingPathComponent("Wendy", isDirectory: true)
                    guard let shared = FileManager.default.containerURL(
                        forSecurityApplicationGroupIdentifier: "group.dev.wendy.WendyCompanion"
                    ) else { throw WendyError(message: "Wendy requires access to the shared app profile.") }
                    directory = shared.appendingPathComponent("Wendy", isDirectory: true)
                    try Self.prepareMobileProfile(legacy: legacy, directory: directory)
                }
                try Self.withCString(directory.path) { try Self.finish(WDInitializeMobile($0)) }
            }
        }

        // Older versions copied the profile to the App Group and kept the
        // original. Protect both copies without replacing newer shared data.
        static func prepareMobileProfile(
            legacy: URL, directory: URL,
            protect: (URL, Bool) throws -> Void = { url, obsolete in
                try GoClient.withCString(url.path) {
                    try GoClient.finish(obsolete ? WDProtectObsoleteMobileProfile($0) : WDProtectMobileProfile($0))
                }
            }
        ) throws {
            let files = FileManager.default
            func excludeFromBackup(_ path: URL) throws {
                var url = path
                var values = URLResourceValues()
                values.isExcludedFromBackup = true
                try url.setResourceValues(values)
            }
            if files.fileExists(atPath: legacy.path) {
                try excludeFromBackup(legacy)
                let sharedExists = files.fileExists(atPath: directory.path)
                try protect(legacy, sharedExists)
                if !sharedExists {
                    // Publish the entire protected directory at once. A failed
                    // copy must not look like a completed migration on retry.
                    let staging = directory.deletingLastPathComponent()
                        .appendingPathComponent(".wendy-\(UUID().uuidString)", isDirectory: true)
                    defer { try? files.removeItem(at: staging) }
                    try files.copyItem(at: legacy, to: staging)
                    try excludeFromBackup(staging)
                    try files.moveItem(at: staging, to: directory)
                }
            }
            try files.createDirectory(at: directory, withIntermediateDirectories: true)
            try excludeFromBackup(directory)
        }
        func setMobileState(active: Bool, account: String, organization: String) async throws {
            try await BlockingWork.run(on: mobileLifecycle, unlessCancelled: false) {
                try Self.withCString(account) { account in
                    try Self.withCString(organization) { organization in
                        try Self.finish(WDSetMobileState(active ? 1 : 0, account, organization))
                    }
                }
            }
        }
        func mobileMeshSummary() async throws -> (String, String) {
            try await perform {
                guard let result = WDMobileMeshSummary() else {
                    throw WendyError(message: "Missing mesh status.")
                }
                defer { WDMeshSummaryFree(result) }
                return (Self.string(result.pointee.state), Self.string(result.pointee.detail))
            }
        }
    #endif

    func initialize(cliPath: String) async throws {
        try await perform { try Self.withCString(cliPath) { try Self.finish(WDInitialize($0)) } }
    }
    func nearbyInventory() async throws -> (devices: [Device], warning: WendyError?) {
        // The backend isolates discovery from device operations; preserve that
        // isolation here so a network scan cannot queue-block logs or controls.
        try await BlockingWork.run(on: discoveryReads) {
            guard let result = WDNearby() else { throw WendyError(message: "Missing devices result.") }
            defer { WDDevicesFree(result) }
            let status = result.pointee.status
            if result.pointee.count == 0 { try Self.check(status) }
            // Devices found another way stay listed; keep the typed reason beside them.
            let warning = Self.optionalString(status.message).map {
                WendyError(message: $0, code: status.error_code, remedy: status.remedy)
            }
            return (Self.deviceRows(result), warning)
        }
    }
    func nearby() async throws -> [Device] { try await nearbyInventory().devices }
    func cloud() async throws -> [Device] { try await perform { try Self.readDevices(WDCloud()) } }
    func login(development: Bool) async throws { try await perform { try Self.finish(WDLogin(development ? 1 : 0)) } }
    func cancelLogin() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDCancelLogin()) } }
    func beginConnection() -> UInt64 { WDBeginConnection() }
    func connect(selector: String, request: UInt64, forgetIdentity: Bool = false, requiresMTLS: Bool = false) async throws -> DeviceConnection {
        try await BlockingWork.run(on: connections) {
            try Self.withCString(selector) {
                try Self.readConnection(forgetIdentity ? WDForgetIdentityAndReconnect($0, request, requiresMTLS ? 1 : 0) : WDConnect($0, request, requiresMTLS ? 1 : 0))
            }
        }
    }

    func disconnect() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDDisconnect()) } }
    func apps() async throws -> [DeviceApp] { try await BlockingWork.run(on: appRequests) { try Self.readApps(WDApps()) } }
    func openApp(_ app: String, session: UInt64) async throws -> URL {
        try await perform {
            try Self.withCString(app) {
                let opened: UnsafeMutablePointer<WDOpenAppResult>?
                if app == "dev.wendy.digital-twin" {
                    guard let bundle = Bundle.main.resourceURL?.appendingPathComponent("DigitalTwin") else {
                        throw WendyError(message: "This app is missing its Digital Twin service.")
                    }
                    opened = try Self.withCString(bundle.path) { WDOpenTwin(session, $0) }
                } else { opened = WDOpenApp($0, session) }
                guard let result = opened else { throw WendyError(message: "Missing app URL result.") }
                defer { WDOpenAppFree(result) }
                try Self.check(result.pointee.status)
                guard let url = URL(string: Self.string(result.pointee.url)), url.scheme == "http", url.host != nil else {
                    throw WendyError(message: "The app has no valid webpage address.")
                }
                return url
            }
        }
    }
    func startApp(_ app: String, session: UInt64) async throws {
        try await BlockingWork.run(on: appRequests) { try Self.withCString(app) { try Self.finish(WDStartApp($0, session)) } }
    }
    func stopApp(_ app: String, session: UInt64) async throws {
        try await BlockingWork.run(on: appRequests) { try Self.withCString(app) { try Self.finish(WDStopApp($0, session)) } }
    }
    func deleteApp(_ app: String, session: UInt64) async throws {
        try await perform { try Self.withCString(app) { try Self.finish(WDDeleteApp($0, session)) } }
    }
    func cameras() async throws -> [Camera] { try await perform { try Self.readCameras(WDCameras()) } }
    func startLogs(app: String, stream: UInt64, session: UInt64) async throws {
        try await perform { try Self.withCString(app) { try Self.finish(WDStartLogs($0, stream, session)) } }
    }
    func stopLogs(stream: UInt64, session: UInt64) async throws {
        try await perform(unlessCancelled: false) { try Self.finish(WDStopLogs(stream, session)) }
    }
    func startCamera(id: UInt32, stream: UInt64, session: UInt64, stableID: String = "") async throws {
        try await perform { try Self.withCString(stableID) { try Self.finish(WDStartCamera(id, stream, session, $0)) } }
    }
    func stopCamera(id: UInt32, stream: UInt64, session: UInt64) async throws {
        try await perform(unlessCancelled: false) { try Self.finish(WDStopCamera(id, stream, session)) }
    }
    func stopCameras(session: UInt64) async throws { try await perform(unlessCancelled: false) { try Self.finish(WDStopCameras(session)) } }
    func startVPN(routes: [VPNRouteSelection], gateway: String = "") async throws -> VPNConfiguration {
        try await perform {
            let strings = CStringStorage()
            defer { withExtendedLifetime(strings) {} }
            var inputs = routes.map { WDRouteInput(selector: strings.add($0.selector), name: strings.add($0.name)) }
            return try inputs.withUnsafeMutableBufferPointer { try Self.readVPN(WDStartVPN($0.baseAddress, $0.count, strings.add(gateway))) }
        }
    }
    func stopVPN() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDStopVPN()) } }
    func shutdown() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDShutdown()) } }

    func resources(session: UInt64) async throws -> ResourceSnapshot {
        try await perform {
            guard let p = WDResources(session) else { throw WendyError(message: "Missing resource result.") }
            defer { WDResourcesFree(p) }
            try Self.check(p.pointee.status)
            return ResourceSnapshot(p.pointee)
        }
    }
    func ports(app: String, session: UInt64) async throws -> [ResourcePort] {
        try await perform {
            try Self.withCString(app) {
                guard let p = WDPorts($0, session) else { throw WendyError(message: "Missing ports result.") }
                defer { WDPortsFree(p) }
                try Self.check(p.pointee.status)
                return UnsafeBufferPointer(start: p.pointee.items, count: p.pointee.count).map {
                    ResourcePort(protocolName: Self.string($0.protocol), address: Self.string($0.address), port: $0.port)
                }
            }
        }
    }

    func poll() async throws -> [BridgeEvent] {
        try await BlockingWork.run(on: events) { try Self.readEvents(WDPollEvents()) }
    }

    private static func readConnection(_ pointer: UnsafeMutablePointer<WDConnectionResult>?) throws -> DeviceConnection {
        guard let pointer else { throw WendyError(message: "Missing connection result.") }
        defer { WDConnectionFree(pointer) }
        try check(pointer.pointee.status)
        return DeviceConnection(session: pointer.pointee.session, lite: pointer.pointee.lite != 0)
    }
    static func readDevices(_ pointer: UnsafeMutablePointer<WDDevicesResult>?) throws -> [Device] {
        guard let pointer else { throw WendyError(message: "Missing devices result.") }
        defer { WDDevicesFree(pointer) }
        try check(pointer.pointee.status)
        return deviceRows(pointer)
    }
    private static func deviceRows(_ pointer: UnsafeMutablePointer<WDDevicesResult>) -> [Device] {
        UnsafeBufferPointer(start: pointer.pointee.items, count: pointer.pointee.count).map {
            Device(id: string($0.id), name: string($0.name), selector: string($0.selector),
                   transport: DeviceTransport($0.transport), address: string($0.address), lite: $0.lite != 0,
                   requiresMTLS: $0.requires_mtls != 0)
        }
    }
    static func readApps(_ pointer: UnsafeMutablePointer<WDAppsResult>?) throws -> [DeviceApp] {
        guard let pointer else { throw WendyError(message: "Missing apps result.") }
        defer { WDAppsFree(pointer) }
        try check(pointer.pointee.status)
        return UnsafeBufferPointer(start: pointer.pointee.items, count: pointer.pointee.count).map {
            DeviceApp(appName: string($0.name), appVersion: optionalString($0.version),
                      runningState: AppState($0.state),
                      services: UnsafeBufferPointer(start: $0.services, count: $0.service_count).map {
                          DeviceApp.Service(name: string($0.name), state: AppState($0.state))
                      }, terminationReason: optionalString($0.termination_reason), httpPort: $0.http_port)
        }
    }
    static func readCameras(_ pointer: UnsafeMutablePointer<WDCamerasResult>?) throws -> [Camera] {
        guard let pointer else { throw WendyError(message: "Missing cameras result.") }
        defer { WDCamerasFree(pointer) }
        try check(pointer.pointee.status)
        return UnsafeBufferPointer(start: pointer.pointee.items, count: pointer.pointee.count).map {
            Camera(id: $0.id, name: string($0.name), path: optionalString($0.path), thermal: $0.thermal != 0, stableID: string($0.stable_id), rosTopic: optionalString($0.topic), isROS2: $0.ros2 != 0)
        }
    }
    private static func readVPN(_ pointer: UnsafeMutablePointer<WDVPNResult>?) throws -> VPNConfiguration {
        guard let pointer else { throw WendyError(message: "Missing VPN result.") }
        defer { WDVPNFree(pointer) }
        try check(pointer.pointee.status)
        let config = pointer.pointee.config
        return VPNConfiguration(endpoint: string(config.endpoint), token: string(config.token),
                                routes: UnsafeBufferPointer(start: config.routes, count: config.route_count).map {
            VPNRoute(selector: string($0.selector), name: string($0.name), address: string($0.address), host: string($0.host))
        }, internet: string(config.internet_address4).isEmpty ? nil : VPNInternetConfiguration(
            address4: string(config.internet_address4), address6: string(config.internet_address6), mtu: Int(config.internet_mtu)),
           bootstrapDirectory: string(config.bootstrap_directory), gateway: string(config.gateway))
    }
    static func readEvents(_ pointer: UnsafeMutablePointer<WDEvents>?) throws -> [BridgeEvent] {
        guard let pointer else { throw WendyError(message: "Missing events result.") }
        defer { WDEventsFree(pointer) }
        return try UnsafeBufferPointer(start: pointer.pointee.items, count: pointer.pointee.count).map {
            let payload: BridgeEvent.Payload
            switch $0.kind {
            case WD_EVENT_LOGIN_URL: payload = .loginURL(string($0.text))
            case WD_EVENT_LOGIN_DONE: payload = .loginDone(string($0.text))
            case WD_EVENT_ACCOUNT_CHANGED: payload = .accountChanged
            case WD_EVENT_LOGIN_ERROR: payload = .loginError(WendyError(message: string($0.text), code: $0.error_code, remedy: $0.remedy))
            case WD_EVENT_VPN_ERROR: payload = .vpnError(WendyError(message: string($0.text), code: $0.error_code, remedy: $0.remedy))
            case WD_EVENT_LOG:
                payload = .log(LogEntry(timestampNanoseconds: $0.log.timestamp_ns,
                                       level: LogLevel($0.log.level), body: string($0.log.body),
                                       app: string($0.log.app), service: string($0.log.service)))
            case WD_EVENT_LOGS_ERROR: payload = .logsError(WendyError(message: string($0.text), code: $0.error_code, remedy: $0.remedy))
            case WD_EVENT_CAMERA_ERROR: payload = .cameraError(WendyError(message: string($0.text), code: $0.error_code, remedy: $0.remedy))
            case WD_EVENT_VIDEO:
                if $0.byte_count == 0 { payload = .video(Data()) }
                else if let bytes = $0.bytes { payload = .video(Data(bytes: bytes, count: $0.byte_count)) }
                else { throw WendyError(message: "Video event has no byte buffer.") }
            case WD_EVENT_THERMAL:
                payload = .thermal(try ThermalCameraFrame($0.thermal, bytes: $0.bytes, count: $0.byte_count))
            case WD_EVENT_JPEG:
                guard let bytes = $0.bytes, $0.byte_count > 0 else { throw WendyError(message: "JPEG event has no byte buffer.") }
                payload = .jpeg(Data(bytes: bytes, count: $0.byte_count))
            default: throw WendyError(message: "Unrecognized Go event type.")
            }
            return BridgeEvent(session: $0.session, stream: $0.stream, payload: payload)
        }
    }
}

struct BridgeEvent {
    enum Payload {
        case loginURL(String), loginDone(String), accountChanged, loginError(WendyError)
        case log(LogEntry), logsError(WendyError), video(Data), jpeg(Data), cameraError(WendyError)
        case thermal(ThermalCameraFrame)
        case vpnError(WendyError)
    }
    let session: UInt64
    let stream: UInt64
    let payload: Payload
}
enum DeviceTransport: String {
    case lan = "LAN", mesh = "Mesh", cloud = "Cloud", usb = "USB"
    init(_ value: WDTransport) {
        switch value {
        case WD_TRANSPORT_MESH: self = .mesh
        case WD_TRANSPORT_CLOUD: self = .cloud
        case WD_TRANSPORT_USB: self = .usb
        default: self = .lan
        }
    }
}
enum AppState: String {
    case stopped = "STOPPED", running = "RUNNING", crashLooping = "CRASH_LOOPING", unknown = "UNKNOWN"
    init(_ value: WDAppState) {
        switch value {
        case WD_APP_STOPPED: self = .stopped
        case WD_APP_RUNNING: self = .running
        case WD_APP_CRASH_LOOPING: self = .crashLooping
        default: self = .unknown
        }
    }
}
struct DeviceConnection { let session: UInt64; let lite: Bool }

struct Device: Identifiable, Hashable {
    let id: String
    let name: String
    let selector: String
    let transport: DeviceTransport
    let address: String
    var lite = false
    var requiresMTLS = false
    var routable: Bool { !lite && (transport == .mesh || transport == .cloud) }
    var title: String { name.isEmpty ? selector : DeviceDisplayName.title(name) }
}
struct DeviceApp: Identifiable, Equatable {
    let appName: String
    var appVersion: String?
    var runningState: AppState
    var services: [Service]
    var terminationReason: String?
    var httpPort: UInt32 = 0
    var hasWebpage: Bool { (1...65535).contains(httpPort) }
    var id: String { appName }
    var state: String { runningState.rawValue }
    struct Service: Identifiable, Equatable {
        var name: String
        var state: AppState
        var id: String { name }
    }
}
struct Camera: Identifiable, Hashable {
    let id: UInt32
    let name: String
    var path: String?
    var thermal = false
    var stableID = ""
    var rosTopic: String?
    var isROS2 = false
    var orderKey: String { !stableID.isEmpty ? stableID : path ?? String(id) }
}
struct VPNRouteSelection { let selector: String; let name: String }

struct CloudAccount: Equatable {
    let state: WDAccountState
    let context: String
    let cloud: String
    let email: String
    var signedIn: Bool { state == WD_ACCOUNT_SIGNED_IN }
    var title: String {
        if state == WD_ACCOUNT_NEEDS_LOGIN { return "Sign in again" }
        return signedIn ? "Signed in" : "Not signed in"
    }
}

struct SavedAccount: Identifiable {
    let account: CloudAccount
    let active: Bool
    var organizationID: String = ""
    var organizationName: String = ""
    var id: String { account.context }
}
