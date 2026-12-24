import WendyHost
import Combine
#if os(macOS)
import AppKit
#else
import UIKit
#endif
import SwiftUI

/// Session and presentation state shared by companion views.
/// Keep one instance in the scene and supply it as an environment object.
/// Run long-lived observers in scene tasks so cancellation follows the UI.
@MainActor
public final class AppModel: ObservableObject {
    var nearbySetupPromptHistory = NearbySetupPromptHistory()
    @Published public internal(set) var nearby: [DiscoveredDevice] = []
    #if os(macOS)
    @Published var nearbyUnitree: [UnitreeRobot] = UnitreeSavedDevices.load()
    @Published var unitreeDiscoveryError: String?
    #endif
    @Published var cloud: [DiscoveredDevice] = []
    @Published public var selection: DiscoveredDevice?
    @Published public var requestedDevice: DiscoveredDevice?
    var setupSessions = 0
    private var experienceObserver: UUID?
    @Published public private(set) var experienceEvents: [ExperienceEvent] = []
    @Published public internal(set) var connected: DiscoveredDevice?
    @Published public private(set) var connectedLite = false
    @Published var appActions: Set<String> = []
    @Published var appDeletion: AppDeletion?
    @Published public internal(set) var apps: [DeviceApp] = []
    @Published var showHiddenApps = false
    @Published private var hiddenAppsByDevice = UserDefaults.standard.dictionary(forKey: "hiddenAppsByDevice") as? [String: [String]] ?? [:]

    var hiddenAppCount: Int { apps.filter { isAppHidden($0.appName) }.count }
    var visibleApps: [DeviceApp] { apps.filter { showHiddenApps || !isAppHidden($0.appName) } }
    func isAppHidden(_ app: String) -> Bool {
        guard let id = connected?.id else { return false }
        return hiddenAppsByDevice[id]?.contains(app) == true
    }
    func setAppHidden(_ app: String, hidden: Bool) {
        guard let id = connected?.id else { return }
        var names = Set(hiddenAppsByDevice[id] ?? [])
        if hidden { names.insert(app) } else { names.remove(app) }
        hiddenAppsByDevice[id] = names.sorted()
        UserDefaults.standard.set(hiddenAppsByDevice, forKey: "hiddenAppsByDevice")
    }
    private var cameraOrder = UserDefaults.standard.dictionary(forKey: "cameraOrderByDevice") as? [String: [String]] ?? [:]
    // Initial reads are session-scoped: a pending response is not an empty inventory.
    @Published private var appsReadSession: UInt64?
    @Published private var camerasReadSession: UInt64?
    var appsInitialLoading: Bool { selectedDeviceReady && appsReadSession != session }
    public var camerasInitialLoading: Bool { selectedDeviceReady && camerasReadSession != session }
    @Published public internal(set) var cameras: [HostCamera] = []
    @Published var logs: [LogEntry] = []
    @Published public internal(set) var cameraFeeds: [CameraFeed] = []
    @Published var logApp = ""
    @Published var connectingDevice: DiscoveredDevice?
    @Published var failedConnection: DiscoveredDevice?
    @Published public internal(set) var connectionError: WendyError?
    private var connectionAttempt: UInt64 = 0
    private let connectDevice: (DiscoveredDevice, UInt64, Bool) async throws -> DeviceConnection

    private let loadDeviceApps: () async throws -> [DeviceApp]
    private let loadDeviceCameras: () async throws -> [HostCamera]
    private let stopDeviceApp: (String, UInt64) async throws -> Void
    private var appsRevision: UInt64 = 0

    /// Uses the shared host session unless supplied a custom connection handler.
    public convenience init(connectDevice: @escaping (DiscoveredDevice, UInt64, Bool) async throws -> DeviceConnection = { device, request, forgetIdentity in
        try await GoClient.shared.connect(selector: device.selector, request: request, forgetIdentity: forgetIdentity, requiresMTLS: device.requiresMTLS)
    }) {
        self.init(loadDeviceApps: { try await GoClient.shared.apps() },
                  loadDeviceCameras: { try await GoClient.shared.cameras() }, connectDevice: connectDevice)
    }

    /// Supplies custom inventory and connection handlers for testing or alternate transports.
    public init(loadDeviceApps: @escaping () async throws -> [DeviceApp],
                loadDeviceCameras: @escaping () async throws -> [HostCamera],
                connectDevice: @escaping (DiscoveredDevice, UInt64, Bool) async throws -> DeviceConnection,
                stopDeviceApp: @escaping (String, UInt64) async throws -> Void = { try await GoClient.shared.stopApp($0, session: $1) }) {
        self.connectDevice = connectDevice
        self.loadDeviceApps = loadDeviceApps
        self.loadDeviceCameras = loadDeviceCameras
        self.stopDeviceApp = stopDeviceApp
    }

    public var selectedDeviceReady: Bool {
        selection != nil && selection?.id == connected?.id && connectingDevice == nil && detailError == nil
    }
    @Published private var nearbyRequest: UUID?
    private var nearbyBrowseStarted = Date.distantPast
    @Published private var cloudRequest: UUID?
    @Published private(set) var nearbyLoaded = false
    @Published private(set) var cloudLoaded = false
    public var nearbyLoading: Bool { nearbyRequest != nil }
    var cloudLoading: Bool { cloudRequest != nil }
    var discovering: Bool { nearbyLoading || cloudLoading }
    @Published public internal(set) var signingIn = false
    @Published public internal(set) var account: CloudAccount?
    @Published public internal(set) var accountError: WendyError?
    @Published public internal(set) var initialized = false
    @_spi(Sites) @Published public var alertFailure: WendyError?
    public var alert: String? {
        get { alertFailure?.message }
        set { alertFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published public internal(set) var nearbyErrorFailure: WendyError?
    var nearbyError: String? {
        get { nearbyErrorFailure?.message }
        set { nearbyErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var cloudErrorFailure: WendyError?
    var cloudError: String? {
        get { cloudErrorFailure?.message }
        set { cloudErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var canForgetIdentity = false
    @Published public internal(set) var detailError: WendyError?
    @Published var appsErrorFailure: WendyError?
    var appsError: String? {
        get { appsErrorFailure?.message }
        set { appsErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var camerasErrorFailure: WendyError?
    public internal(set) var camerasError: String? {
        get { camerasErrorFailure?.message }
        set { camerasErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var logErrorFailure: WendyError?
    var logError: String? {
        get { logErrorFailure?.message }
        set { logErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published public internal(set) var vpnUpdating = false
    @Published public internal(set) var vpnErrorFailure: WendyError?
    var vpnError: String? {
        get { vpnErrorFailure?.message }
        set { vpnErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published public internal(set) var loginURL: URL?
    #if os(iOS)
    let rememberedAIDevices = RememberedAIDevices()
    @Published public var webpage: MobileAppWebpage?
    @Published public internal(set) var mobileCloudAccounts: [SavedAccount] = []
    @Published public internal(set) var mobileCloudOrganizations: [CloudOrganization] = []
    @Published public internal(set) var mobileCloudAccount = ""
    @Published private(set) var mobilePresence: (FleetSnapshot, Date)?
    @Published public var mobileCloudOrganization = ""
    @Published public internal(set) var mobileCloudSelectionLoading = false
    @Published public internal(set) var mobileCloudSelectionError: String?
    @Published public internal(set) var mobileMeshState = "searching"
    @Published public internal(set) var mobileMeshDetail = "Searching for Wendy Net peers…"
    private var mobileRuntimeScope = ""
    private var mobileLifecycleGeneration = 0
    private var mobileWasBackgrounded = false
    public var mobileCloudSelectionKey: String { mobileCloudAccount + "|" + mobileCloudOrganization }
    public var mobileScopeIsCurrent: Bool { mobileCloudSelectionKey == mobileRuntimeScope }
    var mobileCloudSelectionGeneration = 0
    #endif
    public let client = GoClient.shared
    #if os(iOS)
    public let vpn = VPNController()
    #else
    let vpn = VPNController()
    #endif
    @Published private(set) var deviceChat = DeviceChatModel(session: 0)
    private var session: UInt64 = 0
    public var deviceSession: UInt64 { session }
    private var logStream: UInt64 = 0
    private var cameraStream: UInt64 = 0
    private var cameraWallVisible = false
    private var cameraPreviewLimit: Int?
    private var cameraBatch: UInt64 = 0
    private var cameraRecoveryGeneration: UInt64 = 0
    private var starting = false
    private var shuttingDown = false
    /// Run `cleanup.run()` in a scene task so dismissed views can release streams.
    public let cleanup = AsyncActions()

    /// Prepare the shared profile and initialize the session before discovery.
    public func start() async {
        guard !initialized, !starting, ProcessInfo.processInfo.environment["XCTestConfigurationFilePath"] == nil else { return }
        starting = true
        defer { starting = false }
        do {
            #if os(iOS)
            try await client.initializeMobile()
            try await client.setMobileState(active: false, account: "", organization: "")
            #else
            // An empty path selects the embedded broker in standalone builds.
            let helper = Bundle.main.url(forAuxiliaryExecutable: "wendy")
            try await client.initialize(cliPath: helper?.path ?? "")
            #endif
            initialized = true
            await refreshAccount()
            await refreshNearby()
            if account?.signedIn == true { await refreshCloud() }
        } catch { if !Task.isCancelled { alertFailure = WendyError(error) } }
    }

    /// Event delivery and account refreshes share the app task's lifetime.
    /// Consume the shared event stream once per active session.
    public func observeEvents() async {
        guard initialized else { return }
        let refreshes = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        async let reader: Void = receiveEvents(refreshes.continuation)
        for await _ in refreshes.stream {
            await refreshAccount()
            #if os(iOS)
            // Signing in again can keep identical account display metadata.
            // Refresh organizations even when the account task's ID is unchanged.
            await refreshMobileCloudSelection()
            #endif
            await refreshCloud()
            await refreshNearby()
            if let device = selection, let error = detailError,
               PresentedFailure(error).offersDeviceSignIn {
                await retryConnection(device)
            }
        }
        await reader
    }

    private func receiveEvents(_ refreshes: AsyncStream<Void>.Continuation) async {
        defer { refreshes.finish() }
        guard !shuttingDown else { return }
        do {
            for try await event in client.events {
                guard !shuttingDown, !Task.isCancelled else { return }
                receive(event, refreshes: refreshes)
            }
        } catch {
            if !Task.isCancelled && !shuttingDown { alertFailure = WendyError(error) }
        }
    }

    func refreshAccount() async {
        guard initialized else { return }
        do { account = try await client.account(); accountError = nil }
        catch { if !Task.isCancelled { accountError = WendyError(error) } }
    }

    /// Discover nearby devices. Automatic refreshes back off after a denied network permission.
    public func refreshNearby(
        automatic: Bool = false,
        load: () async throws -> (devices: [DiscoveredDevice], warning: WendyError?) = { try await GoClient.shared.nearbyInventory() }
    ) async {
        guard initialized, !nearbyLoading else { return }
        // Access is granted in Settings, outside the app. Check a denied browse
        // again occasionally so nearby devices return without a manual refresh.
        if automatic, nearbyError?.localizedCaseInsensitiveContains("local network access denied") == true,
           Date.now.timeIntervalSince(nearbyBrowseStarted) < 30 { return }
        #if os(iOS)
        let scope = mobileCloudSelectionKey
        guard scope == mobileRuntimeScope else { return }
        #endif
        nearbyBrowseStarted = .now
        let request = UUID()
        nearbyRequest = request
        defer { if nearbyRequest == request { nearbyRequest = nil } }
        #if os(macOS)
        async let robots = UnitreeClient.shared.robots()
        #endif
        do {
            let inventory = try await load()
            guard nearbyRequest == request, !Task.isCancelled else { return }
            #if os(iOS)
            guard scope == mobileCloudSelectionKey else { return }
            #endif
            nearby = inventory.devices
            nearbyLoaded = true
            nearbyErrorFailure = inventory.warning
        }
        catch {
            guard nearbyRequest == request, !Task.isCancelled else { return }
            #if os(iOS)
            guard scope == mobileCloudSelectionKey else { return }
            #endif
            nearbyErrorFailure = WendyError(error)
        }
        #if os(macOS)
        do {
            let discovered = try await robots.robots
            nearbyUnitree = UnitreeSavedDevices.merge(saved: UnitreeSavedDevices.load(), discovered: discovered)
            unitreeDiscoveryError = nil
        }
        catch { if !Task.isCancelled { nearbyUnitree = UnitreeSavedDevices.load(); unitreeDiscoveryError = error.localizedDescription } }
        #endif
    }

    func refreshCloud() async {
        #if os(iOS)
        let account = mobileCloudAccount, organization = mobileCloudOrganization
        guard !account.isEmpty, !organization.isEmpty else { return }
        var fresh: FleetSnapshot?
        let published = await refreshCloud {
            let snapshot = try await self.client.fleet(account: account, org: organization)
            fresh = snapshot
            return snapshot.devices.map(\.device)
        }
        if published, let fresh, account == mobileCloudAccount, organization == mobileCloudOrganization,
           mobileScopeIsCurrent { mobilePresence = (fresh, Date()) }
        #else
        await refreshCloud { try await self.client.cloud() }
        #endif
    }

    @discardableResult
    func refreshCloud(load: () async throws -> [DiscoveredDevice]) async -> Bool {
        guard initialized, !cloudLoading else { return false }
        #if os(iOS)
        let scope = mobileCloudSelectionKey
        guard scope == mobileRuntimeScope else { return false }
        #endif
        let request = UUID()
        cloudRequest = request
        defer { if cloudRequest == request { cloudRequest = nil } }
        do {
            let devices = try await load()
            guard cloudRequest == request, !Task.isCancelled else { return false }
            #if os(iOS)
            guard scope == mobileCloudSelectionKey else { return false }
            #endif
            cloud = devices
            cloudLoaded = true
            cloudError = nil
            return true
        }
        catch {
            guard cloudRequest == request, !Task.isCancelled else { return false }
            #if os(iOS)
            guard scope == mobileCloudSelectionKey else { return false }
            #endif
            cloudErrorFailure = WendyError(error)
            return false
        }
    }

    /// Select and connect to a device. A later connection supersedes this attempt.
    public func connect(_ device: DiscoveredDevice, forgetIdentity: Bool = false, force: Bool = false, loadApps: Bool = true) async {
        let attempt = client.beginConnection()
        connectionAttempt = attempt
        selection = device
        detailError = nil
        failedConnection = nil; connectionError = nil
        canForgetIdentity = false
        if connected?.id == device.id && connected?.selector == device.selector &&
            (!device.requiresMTLS || connected?.requiresMTLS == true) &&
            connectingDevice == nil && !forgetIdentity && !force {
            connectingDevice = nil
            return
        }
        connectingDevice = device
        #if os(iOS)
        webpage = nil
        #endif
        logs = []
        logError = nil
        if connected?.id != device.id { logApp = "" }
        do {
            let connection = try await connectDevice(device, attempt, forgetIdentity)
            guard connectionAttempt == attempt else { return }
            let newSession = connection.session
            connectedLite = connection.lite
            cameraFeeds.forEach { $0.pause() }
            cameraFeeds = []; cameras = []; apps = []; logs = []
            appsReadSession = nil; camerasReadSession = nil
            deviceChat.stop()
            deviceChat = DeviceChatModel(session: newSession)
            session = newSession
            var resolvedDevice = device
            resolvedDevice.lite = connection.lite
            selection = resolvedDevice; connected = resolvedDevice
            #if os(iOS)
            let aiAccount = mobileCloudAccount, aiOrg = mobileCloudOrganization
            let aiDevice = resolvedDevice
            deviceChat.onDeviceDiscovery = { [weak self] models in
                guard let self, self.deviceSession == newSession, self.mobileScopeIsCurrent,
                      self.mobileCloudAccount == aiAccount, self.mobileCloudOrganization == aiOrg else { return }
                self.rememberedAIDevices.discovered(device: aiDevice, models: models, account: aiAccount, organization: aiOrg)
            }
            deviceChat.onDeviceModelUsed = { [weak self] name in
                guard let self, self.deviceSession == newSession, self.mobileScopeIsCurrent,
                      self.mobileCloudAccount == aiAccount, self.mobileCloudOrganization == aiOrg else { return }
                self.rememberedAIDevices.used(deviceID: recordingDeviceID(aiDevice), model: name, account: aiAccount, organization: aiOrg)
            }
            #endif
            recordExperience("Connected", symbol: "checkmark.circle", device: resolvedDevice)
            detailError = nil; appsError = nil; camerasError = nil; logError = nil
            connectingDevice = nil
            await refreshDetails(loadApps: loadApps)
        } catch {
            guard connectionAttempt == attempt else { return }
            connectingDevice = nil
            guard !Task.isCancelled else {
                // A running dial may have committed in Go before its Swift waiter was cancelled.
                connected = nil; connectedLite = false
                return
            }
            canForgetIdentity = (error as? WendyError)?.canForgetIdentity ?? false
            if connected?.id == device.id { connected = nil; connectedLite = false }
            failedConnection = device
            let raw = error.localizedDescription
            let denied = (error as? WendyError)?.code == .networkUnavailable ? await LocalNetworkAccess.denied(selector: device.selector) : false
            guard connectionAttempt == attempt, !Task.isCancelled else { return }
            detailError = denied ? WendyError(message: raw, code: .localNetworkDenied, remedy: .openNetworkSettings) : WendyError(error)
        }
    }

    func retryConnection(_ device: DiscoveredDevice) async {
        if device.transport == .cloud || device.transport == .lan || device.transport == .usb {
            // Reuse the trusted address (or a newer sighting of the same identity).
            // A full discovery scan on every retry adds seconds before any dial.
            var current = device.transport == .cloud ? device : nearby.first(where: { $0.id == device.id }) ?? device
            if device.requiresMTLS { current.requiresMTLS = true }
            await connect(current, force: true)
            return
        }
        let previous = connectionAttempt
        connectingDevice = device
        detailError = nil
        do {
            let refreshed = try await client.nearby()
            guard connectionAttempt == previous, !Task.isCancelled else { return }
            nearby = refreshed
            var current = refreshed.first { $0.id == device.id } ?? device
            if device.requiresMTLS && (current.transport == .usb || current.transport == .lan) {
                // A later sighting may find a new address, but cannot downgrade
                // the security requirement of the selected device on retry.
                current.requiresMTLS = true
            }
            await connect(current, force: true)
        } catch {
            guard connectionAttempt == previous, !Task.isCancelled else { return }
            connectingDevice = nil
            detailError = WendyError(error)
        }
    }

    private func recordExperience(_ title: String, symbol: String, device: DiscoveredDevice) {
        if let recent = experienceEvents.first,
           recent.deviceID == device.id && recent.title == title && Date.now.timeIntervalSince(recent.date) < 60 { return }
        experienceEvents.insert(ExperienceEvent(deviceID: device.id, deviceName: device.title, title: title, symbol: symbol), at: 0)
        experienceEvents = Array(experienceEvents.prefix(100))
    }

    /// Cancel this loop when the scene moves into the background.
    /// Trust, sign-in, and permission failures always remain explicit decisions.
    public func maintainExperience() async {
        let observer = UUID()
        experienceObserver = observer
        defer { if experienceObserver == observer { experienceObserver = nil } }
        var failures = 0
        var lastDiscovery = Date.distantPast
        while !Task.isCancelled && initialized && experienceObserver == observer {
            let retrying = detailError.map(ConnectionRecovery.canRetry) == true
            let delay = retrying ? min(10, pow(2, Double(min(failures + 1, 4)))) : 15
            do { try await Task.sleep(for: .seconds(delay)) } catch { return }
            guard !Task.isCancelled, experienceObserver == observer else { return }
            guard setupSessions == 0 else { continue }
            if let device = selection, connectingDevice == nil,
               let error = detailError, ConnectionRecovery.canRetry(error) {
                await retryConnection(device)
                failures = detailError == nil ? 0 : failures + 1
            } else if selectedDeviceReady {
                let capturedSession = session
                let capturedSelection = selection?.id
                await refreshDetails()
                guard !Task.isCancelled, experienceObserver == observer, setupSessions == 0,
                      session == capturedSession, selection?.id == capturedSelection else { continue }
                if let device = selection, let appError = appsErrorFailure, let cameraError = camerasErrorFailure,
                   ConnectionRecovery.canRetry(appError), ConnectionRecovery.canRetry(cameraError) {
                    await connect(device, force: true)
                }
            }
            guard !Task.isCancelled else { return }
            if Date.now.timeIntervalSince(lastDiscovery) >= 30 {
                await refreshNearby(automatic: true)
                if account?.signedIn == true { await refreshCloud() }
                lastDiscovery = .now
            }
        }
    }

    func openApp(_ app: DeviceApp, expectedSession: UInt64? = nil) async {
        guard selectedDeviceReady, expectedSession == nil || expectedSession == session else { return }
        let capturedSession = session
        do {
            let url = try await client.openApp(app.appName, session: capturedSession)
            guard selectedDeviceReady, session == capturedSession, !Task.isCancelled else { return }
            #if os(macOS)
            if !NSWorkspace.shared.open(url) { alert = "Could not open the app webpage in your browser." }
            #else
            webpage = MobileAppWebpage(url: url, app: app.appName, device: connected?.title ?? "")
            #endif
        } catch {
            guard selectedDeviceReady, session == capturedSession, !Task.isCancelled else { return }
            alertFailure = WendyError(error)
        }
    }

    private enum AppCommand { case start, stop, restart }

    func setAppRunning(_ app: String, running: Bool, expectedSession: UInt64? = nil) async {
        await applyAppCommand(running ? .start : .stop, to: app, session: expectedSession ?? session)
    }

    func restartApp(_ app: String, expectedSession: UInt64) async {
        await applyAppCommand(.restart, to: app, session: expectedSession)
    }

    private func applyAppCommand(_ command: AppCommand, to app: String, session target: UInt64) async {
        guard selectedDeviceReady, target == session, !appActions.contains(app), !Task.isCancelled else { return }
        appActions.insert(app)
        appsRevision &+= 1
        defer { appActions.remove(app) }
        do {
            if command != .start { try await stopDeviceApp(app, target) }
            if command != .stop {
                guard selectedDeviceReady, target == session, !Task.isCancelled else { return }
                try await client.startApp(app, session: target)
            }
        } catch {
            guard selectedDeviceReady, target == session, !Task.isCancelled else { return }
            alertFailure = WendyError(error)
        }
        // A restart can stop successfully and then fail to start. Re-read the
        // agent even on failure so the controls reflect the actual process state.
        guard selectedDeviceReady, target == session, !Task.isCancelled else { return }
        appsRevision &+= 1
        let revision = appsRevision
        do {
            let current = try await loadDeviceApps()
            guard selectedDeviceReady, target == session, revision == appsRevision, !Task.isCancelled else { return }
            apps = current
            appsError = nil
            appsReadSession = target
        } catch {
            if selectedDeviceReady, target == session, revision == appsRevision, !Task.isCancelled { appsErrorFailure = WendyError(error) }
        }
    }

    func requestAppDeletion(_ app: String) {
        guard let connected, !appActions.contains(app) else { return }
        appDeletion = AppDeletion(app: app, device: connected.title, session: session)
    }

    func stopApps(_ selected: [DeviceApp], expectedSession: UInt64) async {
        guard connected != nil, expectedSession == session else { return }
        let names = Set(selected.filter { $0.runningState != .stopped }.map(\.appName))
            .intersection(apps.map(\.appName))
        guard !names.isEmpty, appActions.isDisjoint(with: names) else { return }
        appActions.formUnion(names)
        appsRevision &+= 1
        defer { appActions.subtract(names) }
        var failures = await AppStopBatch.run(names: Array(names), isCurrent: { self.session == expectedSession }, stop: { name in
            try await self.stopDeviceApp(name, expectedSession)
        })
        guard session == expectedSession else { return }
        appsRevision &+= 1
        let revision = appsRevision
        do {
            let updated = try await loadDeviceApps()
            guard session == expectedSession else { return }
            if revision == appsRevision {
                apps = updated
                appsReadSession = expectedSession
            }
        } catch {
            if session == expectedSession, revision == appsRevision {
                failures.append("Refresh: \(error.localizedDescription)")
            }
        }
        guard session == expectedSession else { return }
        if !failures.isEmpty { alert = "Could not complete all app stops:\n" + failures.joined(separator: "\n") }
    }

    func deleteApp(_ target: AppDeletion) async {
        guard target.session == session, connected != nil else {
            alert = "The device connection changed. Select the app again before deleting it."
            return
        }
        guard !appActions.contains(target.app) else { return }
        appActions.insert(target.app)
        appsRevision &+= 1
        defer { appActions.remove(target.app) }
        do {
            try await client.deleteApp(target.app, session: target.session)
            guard session == target.session else { return }
            apps.removeAll { $0.id == target.app }
            if logApp == target.app { logApp = "" }
            appsRevision &+= 1
            let revision = appsRevision
            let updated = try await loadDeviceApps()
            guard session == target.session, revision == appsRevision else { return }
            apps = updated
            appsReadSession = target.session
        } catch {
            guard session == target.session else { return }
            alertFailure = WendyError(error)
        }
    }

    /// Read camera and optionally app inventory for the current device session.
    public func refreshDetails(loadApps: Bool = true) async {
        guard selectedDeviceReady else { return }
        let capturedSession = session
        if loadApps {
            appsRevision &+= 1
            let revision = appsRevision
            do {
                let result = connectedLite ? [] : try await loadDeviceApps()
                guard session == capturedSession, selectedDeviceReady, revision == appsRevision, !Task.isCancelled else { return }
                let previous = Dictionary(uniqueKeysWithValues: apps.map { ($0.id, $0.runningState) })
                if let connected {
                    for app in result where previous[app.id] != nil && previous[app.id] != app.runningState {
                        recordExperience("\(app.appName) · \(app.state)", symbol: "square.stack.3d.up", device: connected)
                    }
                }
                apps = result; appsError = nil
                appsReadSession = capturedSession
            } catch {
                guard session == capturedSession, selectedDeviceReady, revision == appsRevision, !Task.isCancelled else { return }
                appsErrorFailure = WendyError(error)
                appsReadSession = capturedSession
            }
        }
        guard session == capturedSession, selectedDeviceReady, !Task.isCancelled else { return }
        do {
            let result = try await loadDeviceCameras()
            guard session == capturedSession, selectedDeviceReady, !Task.isCancelled else { return }
            cameras = result
            let previous = Dictionary(uniqueKeysWithValues: cameraFeeds.map { ($0.camera.id, $0) })
            for feed in cameraFeeds where !cameras.contains(feed.camera) {
                pauseCamera(feed, manually: false)
            }
            cameraFeeds = cameras.map { camera in
                if let feed = previous[camera.id], feed.camera == camera { return feed }
                return CameraFeed(camera: camera)
            }
            applyCameraOrder()
            camerasError = nil
            camerasReadSession = capturedSession
            if cameraWallVisible { await playCameras() }
        }
        catch { if session == capturedSession && selectedDeviceReady && !Task.isCancelled { camerasErrorFailure = WendyError(error); camerasReadSession = capturedSession } }
    }

    func moveCamera(_ source: String, before target: String) {
        guard let device = connected, source != target,
              let from = cameraFeeds.firstIndex(where: { $0.camera.orderKey == source }),
              cameraFeeds.contains(where: { $0.camera.orderKey == target }) else { return }
        let moving = cameraFeeds.remove(at: from)
        let to = cameraFeeds.firstIndex(where: { $0.camera.orderKey == target }) ?? cameraFeeds.endIndex
        cameraFeeds.insert(moving, at: to)
        cameraOrder[device.id] = cameraFeeds.map { $0.camera.orderKey }
        UserDefaults.standard.set(cameraOrder, forKey: "cameraOrderByDevice")
    }

    private func applyCameraOrder() {
        guard let device = connected, let order = cameraOrder[device.id] else { return }
        cameraFeeds = cameraFeeds.enumerated().sorted { a, b in
            let ai = order.firstIndex(of: a.element.camera.orderKey) ?? order.count + a.offset
            let bi = order.firstIndex(of: b.element.camera.orderKey) ?? order.count + b.offset
            return ai < bi
        }.map(\.element)
    }

    func resources() async throws -> ResourceSnapshot { try await client.resources(session: session) }
    func ports(app: String) async throws -> [ResourcePort] { try await client.ports(app: app, session: session) }

    func observeLogs(
        start: (String, UInt64, UInt64) async throws -> Void = { try await GoClient.shared.startLogs(app: $0, stream: $1, session: $2) },
        stop: (UInt64, UInt64) async throws -> Void = { try await GoClient.shared.stopLogs(stream: $0, session: $1) }
    ) async {
        let capturedSession = session
        let app = logApp
        guard capturedSession != 0, selectedDeviceReady, !Task.isCancelled else { return }
        logs = []
        while !Task.isCancelled && selectedDeviceReady && session == capturedSession && logApp == app {
            logStream &+= 1
            let stream = logStream
            logError = nil
            do { try await start(app, stream, capturedSession) }
            catch {
                if !Task.isCancelled && session == capturedSession && logStream == stream && selectedDeviceReady {
                    logErrorFailure = WendyError(error)
                }
            }
            while !Task.isCancelled && selectedDeviceReady && session == capturedSession && logApp == app && logStream == stream {
                do { try await Task.sleep(for: .seconds(5)) } catch { break }
                if let error = logErrorFailure, ConnectionRecovery.canRetry(error) { break }
            }
            try? await stop(stream, capturedSession)
            // Drop already-queued records after the logs page has closed.
            guard logStream == stream else { return }
            logStream &+= 1
        }
    }

    func showCameraWall(limit: Int? = nil) async {
        let opening = !cameraWallVisible
        cameraWallVisible = true
        cameraPreviewLimit = limit
        if opening {
            for feed in cameraFeeds.prefix(limit ?? cameraFeeds.count) { feed.allowAutoplay() }
        }
        cameraRecoveryGeneration &+= 1
        let generation = cameraRecoveryGeneration
        await playCameras()
        // The camera wall's view task owns retries and cancels on dismissal.
        while !Task.isCancelled {
            do { try await Task.sleep(for: .seconds(2)) } catch { return }
            guard cameraWallVisible, cameraRecoveryGeneration == generation else { return }
            let expectedSession = session
            for feed in cameraFeeds.prefix(cameraPreviewLimit ?? cameraFeeds.count) where feed.shouldAutoStart(at: Date()) {
                guard cameraWallVisible, cameraRecoveryGeneration == generation,
                      session == expectedSession, !Task.isCancelled else { return }
                await playCamera(feed)
            }
        }
    }

    func hideCameraWall() {
        cameraWallVisible = false
        cameraRecoveryGeneration &+= 1
        pauseCameras()
    }

    func playCameras() async {
        cameraBatch &+= 1
        let batch = cameraBatch
        let currentSession = session
        for feed in cameraFeeds.prefix(cameraPreviewLimit ?? cameraFeeds.count) {
            guard cameraWallVisible, cameraBatch == batch, session == currentSession, !Task.isCancelled else { return }
            if !feed.running && !feed.manuallyPaused { await playCamera(feed) }
        }
    }

    func playCamera(_ feed: CameraFeed, inline: Bool = false) async {
        _ = await playOwnedCamera(feed, inline: inline)
    }

    /// Starts a feed from this model’s camera inventory and returns its ownership token.
    /// A zero token means the stream did not start. Pass the token to
    /// ``pauseCamera(_:ownedStream:manually:)`` when the view disappears.
    public func playOwnedCamera(_ feed: CameraFeed, inline: Bool = true) async -> UInt64 {
        guard connected != nil, (cameraWallVisible || inline),
              cameraFeeds.contains(where: { $0 === feed }) else { return 0 }
        cameraStream &+= 1
        let stream = cameraStream
        feed.start(stream: stream)
        let currentSession = session
        do {
            try await client.startCamera(id: feed.camera.id, stream: stream, session: currentSession, stableID: feed.camera.stableID)
        } catch {
            if Task.isCancelled {
                if feed.stream == stream { feed.pause() }
                try? await client.stopCamera(id: feed.camera.id, stream: stream, session: currentSession)
            } else { feed.fail(WendyError(error), stream: stream) }
        }
        return stream
    }

    /// Stops a subscription only if the presenting view still owns it.
    /// Omit the token for an explicit user request to stop the current feed.
    public func pauseCamera(_ feed: CameraFeed, ownedStream: UInt64? = nil, manually: Bool = true) {
        if let ownedStream, ownedStream == 0 || feed.stream != ownedStream { return }
        let stream = feed.stream
        feed.pause(manually: manually)
        guard stream != 0 else { return }
        let currentSession = session
        // The app lifetime owns these cleanup actions, including after a camera
        // view disappears. Shutdown joins them before releasing the backend.
        cleanup.submit { [client] in
            try? await client.stopCamera(id: feed.camera.id, stream: stream, session: currentSession)
        }
    }

    func pauseCameras() {
        cameraBatch &+= 1
        for feed in cameraFeeds { pauseCamera(feed, manually: false) }
    }

    /// Begin sign-in and present the resulting login URL in the host browser.
    public func signIn(development: Bool = false) async {
        guard !signingIn else { return }
        signingIn = true
        do { try await client.login(development: development) }
        catch { signingIn = false; if !Task.isCancelled { alertFailure = WendyError(error) } }
    }

    /// Cancel an in-progress browser sign-in and clear its URL.
    public func cancelLogin() async {
        do { try await client.cancelLogin(); signingIn = false; loginURL = nil }
        catch { if !Task.isCancelled { alertFailure = WendyError(error) } }
    }

    /// Start the provisioned system tunnel, requesting system approval when required.
    public func enableVPN() async {
        guard !vpnUpdating else { return }
        vpnError = nil
        // Check prerequisites before stopping a working tunnel or opening Go relays.
        if let issue = vpn.setupIssue { vpnError = issue; return }
        vpnUpdating = true
        defer { vpnUpdating = false }
        do {
            try await vpn.stop()
            let config = try await client.startVPN(routes: [], gateway: "auto")
            do { try await vpn.start(config) }
            catch { try? await client.stopVPN(); throw error }
        } catch {
            if Task.isCancelled {
                try? await vpn.stop()
                try? await client.stopVPN()
            } else { vpnErrorFailure = WendyError(error) }
        }
    }

    /// Disconnect the system tunnel and release its relay.
    public func disableVPN() async {
        guard !vpnUpdating else { return }
        vpnError = nil
        vpnUpdating = true
        defer { vpnUpdating = false }
        do { try await vpn.stop(); try await client.stopVPN() }
        catch { if !Task.isCancelled { vpnErrorFailure = WendyError(error) } }
    }

    /// Drain pending cleanup and stop the shared session after the last scene closes.
    public func shutdown() async {
        shuttingDown = true
        deviceChat.stop()
        hideCameraWall()
        await cleanup.finishAndWait()
        try? await vpn.stop()
        try? await client.shutdown()
        initialized = false
    }

    func receive(_ event: BridgeEvent, refreshes: AsyncStream<Void>.Continuation) {
        switch event.payload {
        case .loginURL(let text):
            if let url = URL(string: text), url.scheme == "https" {
                loginURL = url
                #if os(macOS)
                NSWorkspace.shared.open(url)
                #endif
            }
        case .accountChanged:
            refreshes.yield(())
        case .loginDone(let payload):
            signingIn = false; loginURL = nil
            #if os(iOS)
            struct LoginSelection: Decodable {
                let Context: String
                let Organization: String
            }
            guard let saved = try? JSONDecoder().decode(LoginSelection.self, from: Data(payload.utf8)),
                  !saved.Context.isEmpty, !saved.Organization.isEmpty else {
                alertFailure = WendyError(message: "Could not read the saved sign-in.")
                return
            }
            // The root scene owns the serialized runtime transition. Change its
            // selection key before allowing any outstanding inventory to publish.
            mobileCloudSelectionGeneration += 1
            mobileCloudSelectionLoading = false
            if saved.Context != mobileCloudAccount || saved.Organization != mobileCloudOrganization {
                nearbyRequest = nil
                cloudRequest = nil
                mobileCloudOrganizations = []
                mobileCloudAccount = saved.Context
                mobileCloudOrganization = saved.Organization
            }
            #endif
            refreshes.yield(())
        case .loginError(let text):
            if signingIn { alertFailure = text }
            signingIn = false; loginURL = nil
        case .vpnError(let text):
            if vpn.enabled && !vpnUpdating { vpnErrorFailure = text }
        default:
            guard event.session == session, selectedDeviceReady else { return }
            switch event.payload {
            case .log(let text):
                guard event.stream == logStream else { return }
                logs.append(text)
                if logs.count > 2000 { logs.removeFirst(logs.count - 2000) }
            case .video, .jpeg, .thermal:
                cameraFeeds.first(where: { $0.stream == event.stream })?.receive(event)
            case .logsError(let text): if event.stream == logStream { logErrorFailure = text }
            case .cameraError: cameraFeeds.first(where: { $0.stream == event.stream })?.receive(event)
            default: break
            }
        }
    }
}

#if os(iOS)
    extension AppModel {
        public var mobileMeshAccountHint: String? {
            guard !mobileCloudOrganization.isEmpty,
                  let selected = mobileCloudAccounts.first(where: { $0.id == mobileCloudAccount }),
                  selected.account.signedIn, selected.organizationID != mobileCloudOrganization else { return nil }
            if mobileCloudAccounts.contains(where: {
                $0.account.signedIn && $0.account.cloud == selected.account.cloud && $0.organizationID == mobileCloudOrganization
            }) {
                return "To use Wendy Net, select the saved account for this organization."
            }
            return "To use Wendy Net, tap Add account and sign in to this organization."
        }

        /// Refreshes saved accounts first so devices can use the certificate scope while names load.
        public func refreshMobileCloudSelection() async {
            await refreshMobileCloudSelection(
                loadAccounts: { try await GoClient.shared.accounts() },
                loadOrganizations: { try await CloudManagementClient().organizations(account: $0) }
            )
        }

        /// Loads the selection from custom providers, ignoring superseded requests.
        public func refreshMobileCloudSelection(
            loadAccounts: () async throws -> [SavedAccount],
            loadOrganizations: (String) async throws -> [CloudOrganization]
        ) async {
            mobileCloudSelectionGeneration += 1
            let request = mobileCloudSelectionGeneration
            mobileCloudSelectionLoading = true
            mobileCloudSelectionError = nil
            defer { if request == mobileCloudSelectionGeneration { mobileCloudSelectionLoading = false } }
            do {
                let accounts = try await loadAccounts()
                guard request == mobileCloudSelectionGeneration else { return }
                let account = accounts.contains(where: { $0.id == mobileCloudAccount }) ? mobileCloudAccount
                    : accounts.first(where: { $0.active })?.id ?? accounts.first?.id ?? ""
                // Account availability is independent of the organization request.
                // A failed Cloud read must not make a saved account look signed out.
                mobileCloudAccounts = accounts
                if account != mobileCloudAccount || account.isEmpty {
                    mobileCloudOrganizations = []
                    mobileCloudOrganization = ""
                }
                mobileCloudAccount = account
                // The saved certificate already scopes this account to its tenant.
                // Publish that scope before any network work so discovery and saved
                // sensors do not wait for the optional organization-name lookup.
                if let saved = accounts.first(where: { $0.id == account }),
                   saved.account.signedIn, !saved.organizationID.isEmpty {
                    mobileCloudOrganization = saved.organizationID
                    if !mobileCloudOrganizations.contains(where: { $0.id == saved.organizationID }) {
                        mobileCloudOrganizations = [CloudOrganization(id: saved.organizationID,
                            name: saved.organizationName.isEmpty ? "Organization" : saved.organizationName)]
                    }
                }
                let organizations = account.isEmpty ? [] : try await loadOrganizations(account)
                guard request == mobileCloudSelectionGeneration else { return }
                // Keep the credential's organization available if the name service
                // omits it. This never grants access; device requests authenticate.
                var choices = organizations
                if let saved = accounts.first(where: { $0.id == account }), saved.account.signedIn,
                   !saved.organizationID.isEmpty, !choices.contains(where: { $0.id == saved.organizationID }) {
                    choices.append(CloudOrganization(id: saved.organizationID,
                        name: saved.organizationName.isEmpty ? "Organization" : saved.organizationName))
                }
                mobileCloudOrganizations = choices
                if !choices.contains(where: { $0.id == mobileCloudOrganization }) {
                    mobileCloudOrganization = choices.first?.id ?? ""
                }
            } catch {
                if request == mobileCloudSelectionGeneration && !Task.isCancelled {
                    mobileCloudSelectionError = error.localizedDescription
                }
            }
        }
        /// Switch the selected account and refresh its organizations.
        public func selectMobileCloudAccount(_ id: String) async {
            guard id != mobileCloudAccount else { return }
            mobileCloudAccount = id
            mobileCloudOrganization = ""
            mobileCloudOrganizations = []
            await refreshMobileCloudSelection()
        }

        /// Run in a scene task keyed by account, organization and foreground state.
        public func runMobileMesh(active: Bool, paused: (() -> Void)? = nil) async {
            guard initialized else { return }
            mobileLifecycleGeneration += 1
            let generation = mobileLifecycleGeneration
            let scope = mobileCloudSelectionKey
            let changed = scope != mobileRuntimeScope
            let reconnect = !changed && mobileWasBackgrounded ? selection : nil
            if !active || changed {
                if !active { mobileWasBackgrounded = true }
                deviceChat.stop()
                hideCameraWall()
                connectionAttempt = client.beginConnection()
                connected = nil
                connectedLite = false
                connectingDevice = nil
                session = 0
                logStream &+= 1
                logs = []
                logError = nil
                logApp = ""
                webpage = nil
                apps = []
                cameras = []
                cameraFeeds = []
                nearbyRequest = nil
                cloudRequest = nil
                if changed {
                    selection = nil
                    requestedDevice = nil
                    appDeletion = nil
                    failedConnection = nil
                    detailError = nil
                    experienceEvents = []
                    nearby = []
                    cloud = []
                    nearbyError = nil
                    cloudError = nil
                    nearbyLoaded = false
                    cloudLoaded = false
                    mobilePresence = nil
                }
            }
            do {
                try await client.setMobileState(
                    active: active,
                    account: mobileCloudAccount,
                    organization: mobileCloudOrganization
                )
                // The embedded broker has drained and released its file locks.
                // Hosts may now relinquish their iOS background assertion. Do
                // this even if the caller was superseded while awaiting cleanup;
                // the host uses its own generation to reject stale completions.
                if !active { paused?() }
                guard generation == mobileLifecycleGeneration, !Task.isCancelled else { return }
                mobileRuntimeScope = scope
                mobileWasBackgrounded = !active
                if !active {
                    mobileMeshState = "paused"
                    mobileMeshDetail = "Wendy Net paused in the background."
                    return
                }
                await refreshAccount()
                if changed { await refreshCloud() }
                if let reconnect {
                    if reconnect.transport == .mesh {
                        // A restarted router must obtain new signed routes before
                        // reconnecting. A saved selection is not reachability proof.
                        let deadline = ContinuousClock.now + .seconds(90)
                        while ContinuousClock.now < deadline {
                            try Task.checkCancellation()
                            guard generation == mobileLifecycleGeneration,
                                selection?.id == reconnect.id else { return }
                            await refreshNearby(automatic: true)
                            if nearby.contains(where: { $0.selector == reconnect.selector }) {
                                await connect(reconnect, force: true)
                                break
                            }
                            try await Task.sleep(for: .seconds(2))
                        }
                    } else {
                        guard generation == mobileLifecycleGeneration, !Task.isCancelled,
                              selection?.id == reconnect.id else { return }
                        await connect(reconnect, force: true)
                    }
                }
                while !Task.isCancelled {
                    let summary = try await client.mobileMeshSummary()
                    try Task.checkCancellation()
                    guard generation == mobileLifecycleGeneration else { return }
                    mobileMeshState = summary.0
                    mobileMeshDetail = summary.1
                    await refreshNearby(automatic: true)
                    try await Task.sleep(for: .seconds(5))
                }
            } catch {
                if !Task.isCancelled && generation == mobileLifecycleGeneration {
                    mobileMeshState = "unavailable"
                    mobileMeshDetail = error.localizedDescription
                    nearbyErrorFailure = WendyError(error)
                }
            }
        }
    }
#endif

struct AppDeletion {
    let app: String
    let device: String
    let session: UInt64
}
