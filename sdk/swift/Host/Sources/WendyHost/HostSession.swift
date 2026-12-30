import Foundation
@_spiOnly import CWendyHost

// Explicit values match internal/shared/failure. Unknown future values are safe.
/// The category of a host failure. Switch on this value instead of matching the error text.
public enum FailureCode: Int32, Sendable {
    /// The host supplied no recognized category.
    case unknown = 0
    /// The operation requires a signed-in account.
    case authenticationRequired = 1
    /// The account’s credentials are no longer valid.
    case credentialsExpired = 2
    /// The selected account differs from the account required by this operation.
    case accountMismatch = 3
    /// The current identity lacks permission for this operation.
    case accessDenied = 4
    /// The presented device identity differs from the trusted identity.
    case identityMismatch = 5
    /// The peer or host rejected the secure connection.
    case secureConnectionRejected = 6
    /// The connection failed or timed out. Check connectivity before retrying.
    case networkUnavailable = 7
    /// The system denied local network access.
    case localNetworkDenied = 8
    /// The connected agent lacks a required capability.
    case agentUpdateRequired = 9
    /// The operation ran out of storage space.
    case storageFull = 10
    /// Another listener occupies the requested port.
    case portInUse = 11
    /// The service is busy or has exhausted a resource limit.
    case serviceBusy = 12
    /// The host cancelled the operation. Swift task cancellation can also throw
    /// `CancellationError`.
    case cancelled = 13
}

/// A suggested recovery action for the UI. The host leaves the decision to the caller.
public enum FailureRemedy: Int32, Sendable {
    /// No specific recovery action was supplied.
    case none = 0
    /// Offer to try again after checking whether the previous command took effect.
    case retry = 1
    /// Prompt the user to authenticate again.
    case signIn = 2
    /// Offer the account picker for this operation.
    case chooseAccount = 3
    /// Direct the user to the system’s network settings.
    case openNetworkSettings = 4
    /// Check the device’s date and time before reconnecting.
    case checkClock = 5
    /// Offer an agent update for the selected device.
    case updateAgent = 6
    /// Ask the user to verify the device identity before changing stored trust.
    case reviewIdentity = 7
    /// Ask the user to make storage available.
    case freeStorage = 8
    /// Let the user select an unused port.
    case choosePort = 9
    /// Defer the next attempt until the service is available.
    case wait = 10
}

/// A user-facing host failure with a machine-readable cause and suggested recovery.
public struct WendyError: LocalizedError, Sendable, Equatable, ExpressibleByStringLiteral {
    /// The failure description supplied by the host.
    public let message: String
    /// Whether the UI can offer identity replacement after the user verifies the device.
    public var canForgetIdentity = false
    /// The failure category, or ``FailureCode/unknown`` for an unrecognized code.
    public var code: FailureCode = .unknown
    /// The recovery action suggested for this particular failure.
    public var remedy: FailureRemedy = .none
    /// The message displayed by Foundation’s localized error handling.
    public var errorDescription: String? { message }

    /// Creates a failure with an optional recovery action and device identity warning.
    public init(message: String, canForgetIdentity: Bool = false, code: FailureCode = .unknown, remedy: FailureRemedy = .none) {
        self.message = message; self.canForgetIdentity = canForgetIdentity
        self.code = code; self.remedy = remedy
    }

    /// Preserves an existing Wendy error or wraps another error’s localized description.
    public init(_ error: Error) {
        self = error as? WendyError ?? WendyError(message: error.localizedDescription)
    }

    /// Creates a message-only failure with no suggested action.
    public init(stringLiteral value: String) { self.init(message: value) }

    /// Converts numeric host values. Unknown codes and remedies fall back to `unknown` and `none`.
    public init(message: String, code: Int32, remedy: Int32, canForgetIdentity: Bool = false) {
        self.init(message: message, canForgetIdentity: canForgetIdentity,
                  code: FailureCode(rawValue: code) ?? .unknown,
                  remedy: FailureRemedy(rawValue: remedy) ?? .none)
    }
}

/// The app’s shared Wendy runtime and primary device connection.
///
/// Call ``initialize(cliPath:)`` before discovery. Read ``events`` once for the app and use
/// ``PreviewSession`` for independent connections. Keep the session identifier returned by each
/// successful connection and discard events for superseded streams.
///
/// Async commands move blocking work off the main actor. Cancellation can discard a result after a
/// command has taken effect. Use explicit stop operations for running subscriptions and
/// ``shutdown()`` when the host exits.
public final class HostSession: Sendable {
    /// The process-wide host. All callers share the active account and primary device.
    public static let shared = HostSession()
    private init() {}
    private let requests = DispatchQueue(label: "dev.wendy.desktop.requests", qos: .userInitiated)
    private let appRequests = DispatchQueue(label: "dev.wendy.desktop.apps", qos: .userInitiated, attributes: .concurrent)
    private let accountReads = DispatchQueue(label: "dev.wendy.desktop.accounts", qos: .userInitiated)
    private let discoveryReads = DispatchQueue(label: "dev.wendy.desktop.discovery", qos: .utility)
    private let connections = DispatchQueue(label: "dev.wendy.desktop.connections", qos: .userInitiated)
    private let mobileLifecycle = DispatchQueue(label: "dev.wendy.mobile.lifecycle", qos: .userInitiated)

    @_spi(Bridge) public func perform<T: Sendable>(unlessCancelled: Bool = true, _ work: @escaping @Sendable () throws -> T) async throws -> T {
        try await BlockingWork.run(on: requests, unlessCancelled: unlessCancelled, work)
    }
    @_spi(Bridge) public static func check(_ status: WDStatus) throws {
        if let message = status.message {
            throw WendyError(message: String(cString: message), code: status.error_code, remedy: status.remedy, canForgetIdentity: status.can_forget_identity != 0)
        }
    }
    @_spi(Bridge) public static func finish(_ pointer: UnsafeMutablePointer<WDStatus>?) throws {
        guard let pointer else { throw WendyError(message: "Missing Go status.") }
        defer { WDStatusFree(pointer) }
        try check(pointer.pointee)
    }
    @_spi(Bridge) public static func string(_ pointer: UnsafeMutablePointer<CChar>?) -> String {
        pointer.map { String(cString: $0) } ?? ""
    }
    private static func optionalString(_ pointer: UnsafeMutablePointer<CChar>?) -> String? {
        let value = string(pointer)
        return value.isEmpty ? nil : value
    }
    @_spi(Bridge) public static func withCString<T>(_ value: String, _ body: (UnsafeMutablePointer<CChar>) throws -> T) rethrows -> T {
        try value.withCString { try body(UnsafeMutablePointer(mutating: $0)) }
    }

    /// Returns the active account’s sign-in state, including when signed out.
    public func account() async throws -> CloudAccount {
        try await BlockingWork.run(on: accountReads) {
            guard let pointer = WDAccount() else { throw WendyError(message: "Missing account result.") }
            defer { WDAccountFree(pointer) }
            try Self.check(pointer.pointee.status)
            return CloudAccount(state: pointer.pointee.state, context: Self.string(pointer.pointee.context), cloud: Self.string(pointer.pointee.cloud), email: Self.string(pointer.pointee.email))
        }
    }

    /// Lists saved accounts and their selected organizations.
    public func accounts() async throws -> [SavedAccount] {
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
        /// Updates the iOS foreground state and selected account scope. Suspending or changing
        /// scope retires existing connections and previews. Recreate them after resuming.
        public func setMobileState(active: Bool, account: String, organization: String) async throws {
            try await BlockingWork.run(on: mobileLifecycle, unlessCancelled: false) {
                try Self.withCString(account) { account in
                    try Self.withCString(organization) { organization in
                        try Self.finish(WDSetMobileState(active ? 1 : 0, account, organization))
                    }
                }
            }
        }

        /// Returns the current mesh state followed by its detail message.
        public func mobileMeshSummary() async throws -> (String, String) {
            try await perform {
                guard let result = WDMobileMeshSummary() else {
                    throw WendyError(message: "Missing mesh status.")
                }
                defer { WDMeshSummaryFree(result) }
                return (Self.string(result.pointee.state), Self.string(result.pointee.detail))
            }
        }
    #endif

    /// Configures the mesh broker once before discovery. Pass an empty string for embedded
    /// operation. On macOS a nonempty path must point to an executable Wendy helper.
    public func initialize(cliPath: String) async throws {
        try await perform { try Self.withCString(cliPath) { try Self.finish(WDInitialize($0)) } }
    }

    #if os(macOS)
        /// Checks the agent at an explicit address once, with a 15-second deadline.
        ///
        /// Supply the expected board and release together for a WendyOS image.
        /// Omit both for an agent-only installation. Requiring enrollment also checks
        /// provisioning status. Success does not establish application readiness.
        /// The current device session remains connected throughout the check.
        public func verifyFirstBoot(
            at address: String, deviceType: String? = nil, osVersion: String? = nil,
            requireEnrollment: Bool = false
        ) async throws {
            let host = address.trimmingCharacters(in: .whitespacesAndNewlines)
            let board = deviceType?.trimmingCharacters(in: .whitespacesAndNewlines)
            let version = osVersion?.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !host.isEmpty, (board == nil) == (version == nil),
                board?.isEmpty != true, version?.isEmpty != true,
                ![host, board ?? "", version ?? ""].contains(where: { $0.utf8.contains(0) })
            else { throw WendyError(message: "Check the device address, board and release.") }
            try await BlockingWork.run(on: discoveryReads) {
                try Self.withCString(host) { address in
                    try Self.withCString(board ?? "") { device in
                        try Self.withCString(version ?? "") { release in
                            try Self.finish(WDVerifyFirstBoot(address, device, release, requireEnrollment ? 1 : 0))
                        }
                    }
                }
            }
        }
    #endif

    /// Discovers nearby devices and preserves partial results. Check `warning` when a discovery
    /// route fails. A failure with no devices throws.
    public func nearbyInventory() async throws -> (devices: [DiscoveredDevice], warning: WendyError?) {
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

    /// Returns nearby devices, omitting partial discovery warnings. Use ``nearbyInventory()`` to
    /// present those warnings.
    public func nearby() async throws -> [DiscoveredDevice] { try await nearbyInventory().devices }

    /// Lists cloud devices accessible to the active account.
    public func cloud() async throws -> [DiscoveredDevice] { try await perform { try Self.readDevices(WDCloud()) } }

    /// Starts browser sign-in, replacing any previous attempt. Use `development` only for the
    /// development environment. Handle the browser URL, completion and failure through ``events``.
    public func login(development: Bool) async throws { try await perform { try Self.finish(WDLogin(development ? 1 : 0)) } }

    /// Retires the active sign-in attempt, including when called by a cancelled task.
    public func cancelLogin() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDCancelLogin()) } }

    /// Reserves a new request ID and cancels any previous pending dial. Pass this ID to the next
    /// connection attempt.
    public func beginConnection() -> UInt64 { WDBeginConnection() }

    /// Opens the primary connection and returns the session ID for subsequent commands.
    ///
    /// Pass the latest ``beginConnection()`` result and the selector and mutual TLS policy from the
    /// same device. Set `forgetIdentity` only after verifying an identity change with the user. To
    /// supersede a pending dial, reserve another request.
    public func connect(selector: String, request: UInt64, forgetIdentity: Bool = false, requiresMTLS: Bool = false) async throws -> DeviceConnection {
        try await BlockingWork.run(on: connections) {
            try Self.withCString(selector) {
                try Self.readConnection(forgetIdentity ? WDForgetIdentityAndReconnect($0, request, requiresMTLS ? 1 : 0) : WDConnect($0, request, requiresMTLS ? 1 : 0))
            }
        }
    }

    /// Cancels pending dials and releases the primary connection and its subscriptions. The host
    /// remains available for a new connection.
    public func disconnect() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDDisconnect()) } }

    /// Lists apps and service states on the primary device.
    public func apps() async throws -> [DeviceApp] { try await BlockingWork.run(on: appRequests) { try Self.readApps(WDApps()) } }

    /// Returns an HTTP endpoint for the named app on the specified session. Keep the connection
    /// open while using the URL.
    public func openApp(_ app: String, session: UInt64) async throws -> URL {
        try await perform {
            try Self.withCString(app) {
                let opened: UnsafeMutablePointer<WDOpenAppResult>?
                if app == "dev.wendy.digital-twin" {
                    guard let bundle = Bundle.main.resourceURL?.appendingPathComponent("DigitalTwin") else {
                        throw WendyError(message: "This app is missing its Digital Twin service.")
                    }
                    opened = Self.withCString(bundle.path) { WDOpenTwin(session, $0) }
                } else { opened = WDOpenApp($0, session) }
                return try Self.readAppURL(opened)
            }
        }
    }

    static func readAppURL(_ opened: UnsafeMutablePointer<WDOpenAppResult>?) throws -> URL {
        guard let result = opened else { throw WendyError(message: "Missing app URL result.") }
        defer { WDOpenAppFree(result) }
        try check(result.pointee.status)
        guard let url = URL(string: string(result.pointee.url)), url.scheme == "http", url.host != nil else {
            throw WendyError(message: "The app has no valid webpage address.")
        }
        return url
    }

    /// Requests that the device start the app identified by ``DeviceApp/id``.
    public func startApp(_ app: String, session: UInt64) async throws {
        try await BlockingWork.run(on: appRequests) { try Self.withCString(app) { try Self.finish(WDStartApp($0, session)) } }
    }

    /// Requests that the device stop the named app while leaving it installed.
    public func stopApp(_ app: String, session: UInt64) async throws {
        try await BlockingWork.run(on: appRequests) { try Self.withCString(app) { try Self.finish(WDStopApp($0, session)) } }
    }

    /// Removes the named app from the connected device. Obtain user confirmation first.
    public func deleteApp(_ app: String, session: UInt64) async throws {
        try await perform { try Self.withCString(app) { try Self.finish(WDDeleteApp($0, session)) } }
    }

    /// Refreshes the primary device’s camera list. Use the returned identifiers when starting a
    /// stream.
    public func cameras() async throws -> [HostCamera] { try await perform { try Self.readCameras(WDCameras()) } }

    /// Replaces the log subscription. Supply a strictly increasing nonzero stream ID and pass an
    /// empty app name for all apps. Read matching log entries and failures from ``events``.
    public func startLogs(app: String, stream: UInt64, session: UInt64) async throws {
        try await perform { try Self.withCString(app) { try Self.finish(WDStartLogs($0, stream, session)) } }
    }

    /// Stops the log subscription only if its stream and session still match.
    public func stopLogs(stream: UInt64, session: UInt64) async throws {
        try await perform(unlessCancelled: false) { try Self.finish(WDStopLogs(stream, session)) }
    }

    /// Starts or replaces the stream for one camera on the primary device.
    ///
    /// Supply a fresh nonzero stream ID to distinguish late events. Pass the camera’s stable ID
    /// when available to guard against device renumbering. Read video, thermal images and stream
    /// errors from ``events``.
    public func startCamera(id: UInt32, stream: UInt64, session: UInt64, stableID: String = "") async throws {
        try await perform { try Self.withCString(stableID) { try Self.finish(WDStartCamera(id, stream, session, $0)) } }
    }

    /// Stops the matching stream. A zero stream ID stops the camera’s current stream regardless of
    /// its ID.
    public func stopCamera(id: UInt32, stream: UInt64, session: UInt64) async throws {
        try await perform(unlessCancelled: false) { try Self.finish(WDStopCamera(id, stream, session)) }
    }

    /// Stops every camera on the supplied primary session. Independent previews remain open.
    public func stopCameras(session: UInt64) async throws { try await perform(unlessCancelled: false) { try Self.finish(WDStopCameras(session)) } }

    /// Ends the host’s event feed and releases connections, previews and subscriptions. Reserve
    /// this for app shutdown.
    public func shutdown() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDShutdown()) } }

    private static func readConnection(_ pointer: UnsafeMutablePointer<WDConnectionResult>?) throws -> DeviceConnection {
        guard let pointer else { throw WendyError(message: "Missing connection result.") }
        defer { WDConnectionFree(pointer) }
        try check(pointer.pointee.status)
        return DeviceConnection(session: pointer.pointee.session, lite: pointer.pointee.lite != 0)
    }
    @_spi(Bridge) public static func readDevices(_ pointer: UnsafeMutablePointer<WDDevicesResult>?) throws -> [DiscoveredDevice] {
        guard let pointer else { throw WendyError(message: "Missing devices result.") }
        defer { WDDevicesFree(pointer) }
        try check(pointer.pointee.status)
        return deviceRows(pointer)
    }
    private static func deviceRows(_ pointer: UnsafeMutablePointer<WDDevicesResult>) -> [DiscoveredDevice] {
        UnsafeBufferPointer(start: pointer.pointee.items, count: pointer.pointee.count).map {
            DiscoveredDevice(id: string($0.id), name: string($0.name), selector: string($0.selector),
                   transport: DeviceTransport($0.transport), address: string($0.address), lite: $0.lite != 0,
                   requiresMTLS: $0.requires_mtls != 0)
        }
    }
    @_spi(Bridge) public static func readApps(_ pointer: UnsafeMutablePointer<WDAppsResult>?) throws -> [DeviceApp] {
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
    @_spi(Bridge) public static func readCameras(_ pointer: UnsafeMutablePointer<WDCamerasResult>?) throws -> [HostCamera] {
        guard let pointer else { throw WendyError(message: "Missing cameras result.") }
        defer { WDCamerasFree(pointer) }
        try check(pointer.pointee.status)
        return UnsafeBufferPointer(start: pointer.pointee.items, count: pointer.pointee.count).map {
            HostCamera(id: $0.id, name: string($0.name), path: optionalString($0.path), thermal: $0.thermal != 0, stableID: string($0.stable_id), rosTopic: optionalString($0.topic), isROS2: $0.ros2 != 0)
        }
    }
    @_spi(Bridge) public static func readEvents(_ pointer: UnsafeMutablePointer<WDEvents>?) throws -> [BridgeEvent] {
        guard let pointer else { throw WendyError(message: "Missing events result.") }
        defer { WDEventsFree(pointer) }
        return try UnsafeBufferPointer(start: pointer.pointee.items, count: pointer.pointee.count).map {
            let payload: BridgeEvent.Payload
            switch $0.kind {
            case WD_EVENT_ACCOUNT_CHANGED: payload = .accountChanged
            case WD_EVENT_LOGIN_URL: payload = .loginURL(string($0.text))
            case WD_EVENT_LOGIN_DONE: payload = .loginDone(string($0.text))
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

/// A value copied from the host’s event feed. Match both identifiers before applying a subscription
/// event to a view.
public struct BridgeEvent: Sendable {
    /// Associates a payload with its originating session and stream.
    public init(session: UInt64, stream: UInt64, payload: Payload) {
        self.session = session
        self.stream = stream
        self.payload = payload
    }

    /// The operation-specific content of an event.
    public enum Payload: Sendable {
        /// Refresh account state without completing the current browser login.
        case accountChanged
        /// The URL to open in a browser for the current login.
        case loginURL(String)
        /// The saved context and tenant as JSON for the owning host.
        case loginDone(String)
        /// The active sign-in attempt failed.
        case loginError(WendyError)
        /// One record from the selected log subscription.
        case log(LogEntry)
        /// The log stream reported a failure.
        case logsError(WendyError)
        /// An ordered Annex B H.264 chunk. Feed every chunk for this stream to the same decoder.
        case video(Data)
        /// A complete JPEG image.
        case jpeg(Data)
        /// The camera stream reported a failure.
        case cameraError(WendyError)
        /// A rendered thermal frame with measurements.
        case thermal(ThermalCameraFrame)
        /// A VPN route reported a failure.
        case vpnError(WendyError)
    }

    /// The connection that emitted this event. App-wide events may use zero.
    public let session: UInt64
    /// The subscription identifier for logs or camera frames. A preview uses its own ID.
    public let stream: UInt64
    /// The frame, log entry, lifecycle change or error to handle.
    public let payload: Payload
}

/// How the host reaches a discovered device.
public enum DeviceTransport: String, Sendable {
    /// Local network discovery.
    case lan = "LAN"
    /// An authenticated mesh route.
    case mesh = "Mesh"
    /// A route through Wendy Cloud.
    case cloud = "Cloud"
    /// A direct USB connection.
    case usb = "USB"
    /// Maps the host transport value, defaulting to LAN for unknown values.
    @_spi(Bridge) public init(_ value: WDTransport) {
        switch value {
        case WD_TRANSPORT_MESH: self = .mesh
        case WD_TRANSPORT_CLOUD: self = .cloud
        case WD_TRANSPORT_USB: self = .usb
        default: self = .lan
        }
    }
}

/// The running state reported for an app or one of its services.
public enum AppState: String, Sendable {
    /// The app or service is stopped.
    case stopped = "STOPPED"
    /// The app or service is running.
    case running = "RUNNING"
    /// Repeated failures are causing restarts.
    case crashLooping = "CRASH_LOOPING"
    /// The host did not recognize a running state.
    case unknown = "UNKNOWN"
    /// Maps an unrecognized host state to unknown.
    @_spi(Bridge) public init(_ value: WDAppState) {
        switch value {
        case WD_APP_STOPPED: self = .stopped
        case WD_APP_RUNNING: self = .running
        case WD_APP_CRASH_LOOPING: self = .crashLooping
        default: self = .unknown
        }
    }
}

/// The result of opening the primary device connection. Retain its session ID until disconnect or
/// replacement.
public struct DeviceConnection: Sendable {
    /// Describes an existing connection. Constructing a value does not open the device.
    public init(session: UInt64, lite: Bool) {
        self.session = session
        self.lite = lite
    }

    /// The current connection token required for device operations.
    public let session: UInt64
    /// Whether the connected device runs Wendy Lite.
    public let lite: Bool
}

/// A discovered target and the transport policy required to reach it.
public struct DiscoveredDevice: Identifiable, Hashable, Sendable {
    /// Describes a discovery result. Preserve `requiresMTLS` when copying a device across views.
    public init(id: String, name: String, selector: String, transport: DeviceTransport, address: String, lite: Bool = false, requiresMTLS: Bool = false) {
        self.id = id
        self.name = name
        self.selector = selector
        self.transport = transport
        self.address = address
        self.lite = lite
        self.requiresMTLS = requiresMTLS
    }

    /// Identity of this discovery result. Use the selector to open a connection.
    public let id: String
    /// Human-readable device name. Different devices can share a name.
    public let name: String
    /// Opaque connection target. Pass it unchanged along with ``requiresMTLS``.
    public let selector: String
    /// The discovery route for this target.
    public let transport: DeviceTransport
    /// The address reported for display. Connect using ``selector``.
    public let address: String
    /// Whether this discovery result identifies a Wendy Lite device.
    public var lite = false
    /// Whether this target requires mutually authenticated TLS.
    public var requiresMTLS = false
    /// Whether the device is a full Wendy target reachable via mesh or cloud.
    public var routable: Bool { !lite && (transport == .mesh || transport == .cloud) }
}

/// An installed app with its running state and optional web endpoint.
public struct DeviceApp: Identifiable, Equatable, Sendable {
    /// Creates an app snapshot. Use zero if no HTTP port was advertised.
    public init(appName: String, appVersion: String? = nil, runningState: AppState, services: [Service], terminationReason: String? = nil, httpPort: UInt32 = 0) {
        self.appName = appName
        self.appVersion = appVersion
        self.runningState = runningState
        self.services = services
        self.terminationReason = terminationReason
        self.httpPort = httpPort
    }

    /// App identifier as reported by the device.
    public let appName: String
    /// Installed version when the device supplied one.
    public var appVersion: String?
    /// State of the overall app at the time of the query.
    public var runningState: AppState
    /// Individual service states for apps that expose them.
    public var services: [Service]
    /// Last reported reason the app stopped, when supplied by the agent.
    public var terminationReason: String?
    /// Advertised HTTP port. Check ``hasWebpage`` before offering to open the app.
    public var httpPort: UInt32 = 0
    /// Whether the device advertised a valid HTTP port.
    public var hasWebpage: Bool { (1...65535).contains(httpPort) }

    /// The app name accepted by start, stop, delete and open operations.
    public var id: String { appName }

    /// Raw state string for display or serialization. Use ``runningState`` for comparisons.
    public var state: String { runningState.rawValue }

    /// A named service within an app, with its own running state.
    public struct Service: Identifiable, Equatable, Sendable {
        /// Name of this service within its app.
        public var name: String
        /// The service’s own running state.
        public var state: AppState
        /// Service name scoped to its parent app.
        public var id: String { name }

        /// Creates a service snapshot identified by its name.
        public init(name: String, state: AppState) { self.name = name; self.state = state }
    }
}

/// A camera, thermal source or ROS 2 image topic reported by the device.
public struct HostCamera: Identifiable, Hashable, Sendable {
    /// Describes a camera from a device snapshot. Preserve the stable ID when available.
    public init(id: UInt32, name: String, path: String? = nil, thermal: Bool = false, stableID: String = "", rosTopic: String? = nil, isROS2: Bool = false) {
        self.id = id
        self.name = name
        self.path = path
        self.thermal = thermal
        self.stableID = stableID
        self.rosTopic = rosTopic
        self.isROS2 = isROS2
    }

    /// Numeric identifier from the latest device list. It can change after reconnection.
    public let id: UInt32
    /// Display name supplied by the camera inventory.
    public let name: String
    /// Optional device-side path for this video source.
    public var path: String?
    /// Whether the source advertises thermal frames.
    public var thermal = false
    /// Device-provided identity used to select a camera across refreshes. An empty value means
    /// unavailable.
    public var stableID = ""
    /// ROS topic associated with this source, when supplied.
    public var rosTopic: String?
    /// Whether this camera represents a ROS 2 topic.
    public var isROS2 = false
    /// A sorting key that prefers stable identity, then path, then numeric ID. Use the stable ID
    /// itself to request playback.
    public var orderKey: String { !stableID.isEmpty ? stableID : path ?? String(id) }
}

/// The active or saved cloud context and its authentication state.
public struct CloudAccount: Equatable, Sendable {
    /// Describes a signed-in account for previews or a custom account provider.
    /// Creating a snapshot neither authenticates the caller nor stores credentials.
    public static func signedIn(context: String, cloud: String, email: String) -> Self {
        Self(state: WD_ACCOUNT_SIGNED_IN, context: context, cloud: cloud, email: email)
    }

    /// Describes an existing account without selecting it or starting login.
    @_spi(Bridge) public init(state: WDAccountState, context: String, cloud: String, email: String) {
        self.state = state
        self.context = context
        self.cloud = cloud
        self.email = email
    }

    /// Authentication state returned by the host. Use ``signedIn`` for a simple check.
    @_spi(Bridge) public let state: WDAccountState
    /// The account context to pass to account-scoped operations.
    public let context: String
    /// Cloud environment associated with this context.
    public let cloud: String
    /// Account email when available.
    public let email: String
    /// Whether the current account state reports an active sign-in.
    public var signedIn: Bool { state == WD_ACCOUNT_SIGNED_IN }

    /// A short sign-in status label.
    public var title: String {
        if state == WD_ACCOUNT_NEEDS_LOGIN { return "Sign in again" }
        return signedIn ? "Signed in" : "Not signed in"
    }
}

/// A locally saved account with its last selected organization.
public struct SavedAccount: Identifiable, Sendable {
    /// Creates a saved-account snapshot. Empty organization fields indicate no supplied selection.
    public init(account: CloudAccount, active: Bool, organizationID: String = "", organizationName: String = "") {
        self.account = account
        self.active = active
        self.organizationID = organizationID
        self.organizationName = organizationName
    }

    /// The stored context and its authentication state.
    public let account: CloudAccount
    /// Whether this account is currently selected.
    public let active: Bool
    /// Identifier of the account’s selected organization, or an empty string when unavailable.
    public var organizationID: String = ""
    /// Display name of the selected organization, when known.
    public var organizationName: String = ""
    /// The account’s context identifier.
    public var id: String { account.context }
}
