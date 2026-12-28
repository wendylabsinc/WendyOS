#if os(macOS)
import AppKit
#else
import UIKit
#endif
import SwiftUI

@MainActor
final class AppModel: ObservableObject {
    var nearbySetupPromptHistory = NearbySetupPromptHistory()
    @Published var nearby: [Device] = []
    #if os(macOS)
    @Published var nearbyUnitree: [UnitreeRobot] = UnitreeSavedDevices.load()
    @Published var unitreeDiscoveryError: String?
    #endif
    @Published var cloud: [Device] = []
    @Published var selection: Device?
    @Published var requestedDevice: Device?
    var setupSessions = 0
    private var experienceObserver: UUID?
    @Published private(set) var experienceEvents: [ExperienceEvent] = []
    @Published var connected: Device?
    @Published private(set) var connectedLite = false
    @Published var appActions: Set<String> = []
    @Published var appDeletion: AppDeletion?
    @Published var apps: [DeviceApp] = []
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
    var camerasInitialLoading: Bool { selectedDeviceReady && camerasReadSession != session }

    private static let refreshSeconds = 15
    private var cameraRevision: UInt64 = 0
    private var publishedCameraRevision: UInt64 = 0
    private var cameraErrorRevision: UInt64 = 0
    private var liteCameraRequest: UInt64?
    private var isMobileLite: Bool {
        #if os(iOS)
        connectedLite
        #else
        false
        #endif
    }
    @Published var cameras: [Camera] = []
    @Published var logs: [LogEntry] = []
    @Published var cameraFeeds: [CameraFeed] = []
    @Published private var selectedLiteModes: [UInt32: UUID] = [:]

    // The viewfinder can select any channel. Only the mobile wall autoplays
    // them together, and SensorLink permits one active mode per physical input.
    var cameraWallFeeds: [CameraFeed] {
        guard isMobileLite else { return cameraFeeds }
        return cameraFeeds.filter { feed in
            guard let input = feed.camera.liteInput else { return true }
            if let selected = selectedLiteModes[input] { return feed.id == selected }
            return feed.camera.litePreferred
        }
    }
    @Published var logApp = ""
    @Published var connectingDevice: Device?
    @Published var failedConnection: Device?
    @Published var connectionError: WendyError?
    private var connectionAttempt: UInt64 = 0
    private let connectDevice: (Device, UInt64, Bool) async throws -> DeviceConnection

    private let loadDeviceApps: () async throws -> [DeviceApp]
    private let loadDeviceCameras: () async throws -> [Camera]
    private let stopDeviceApp: (String, UInt64) async throws -> Void
    private var appsRevision: UInt64 = 0

    convenience init(connectDevice: @escaping (Device, UInt64, Bool) async throws -> DeviceConnection = { device, request, forgetIdentity in
        try await GoClient.shared.connect(selector: device.selector, request: request, forgetIdentity: forgetIdentity, requiresMTLS: device.requiresMTLS)
    }) {
        self.init(loadDeviceApps: { try await GoClient.shared.apps() },
                  loadDeviceCameras: { try await GoClient.shared.cameras() }, connectDevice: connectDevice)
    }

    init(loadDeviceApps: @escaping () async throws -> [DeviceApp],
         loadDeviceCameras: @escaping () async throws -> [Camera],
         connectDevice: @escaping (Device, UInt64, Bool) async throws -> DeviceConnection,
         stopDeviceApp: @escaping (String, UInt64) async throws -> Void = { try await GoClient.shared.stopApp($0, session: $1) }) {
        self.connectDevice = connectDevice
        self.loadDeviceApps = loadDeviceApps
        self.loadDeviceCameras = loadDeviceCameras
        self.stopDeviceApp = stopDeviceApp
    }

    var selectedDeviceReady: Bool {
        selection != nil && selection?.id == connected?.id && connectingDevice == nil && detailError == nil
    }
    @Published private var nearbyRequest: UUID?
    private var nearbyBrowseStarted = Date.distantPast
    @Published private var cloudRequest: UUID?
    @Published private(set) var nearbyLoaded = false
    @Published private(set) var cloudLoaded = false
    var nearbyLoading: Bool { nearbyRequest != nil }
    var cloudLoading: Bool { cloudRequest != nil }
    var discovering: Bool { nearbyLoading || cloudLoading }
    @Published var signingIn = false
    @Published var account: CloudAccount?
    @Published var accountError: WendyError?
    @Published var initialized = false
    @Published var alertFailure: WendyError?
    var alert: String? {
        get { alertFailure?.message }
        set { alertFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var nearbyErrorFailure: WendyError?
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
    @Published var detailError: WendyError?
    @Published var appsErrorFailure: WendyError?
    var appsError: String? {
        get { appsErrorFailure?.message }
        set { appsErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var camerasErrorFailure: WendyError?
    var camerasError: String? {
        get { camerasErrorFailure?.message }
        set { camerasErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var logErrorFailure: WendyError?
    var logError: String? {
        get { logErrorFailure?.message }
        set { logErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var vpnUpdating = false
    @Published var vpnErrorFailure: WendyError?
    var vpnError: String? {
        get { vpnErrorFailure?.message }
        set { vpnErrorFailure = newValue.map { WendyError(message: $0) } }
    }
    @Published var loginURL: URL?
    #if os(iOS)
    let rememberedAIDevices = RememberedAIDevices()
    @Published var webpage: MobileAppWebpage?
    @Published var mobileCloudAccounts: [SavedAccount] = []
    @Published var mobileCloudOrganizations: [CloudOrganization] = []
    @Published var mobileCloudAccount = ""
    @Published private(set) var mobilePresence: (FleetSnapshot, Date)?
    @Published var mobileCloudOrganization = ""
    @Published var mobileCloudSelectionLoading = false
    @Published var mobileCloudSelectionError: String?
    @Published var mobileMeshState = "searching"
    @Published var mobileMeshDetail = "Searching for Wendy Net peers…"
    private var mobileRuntimeScope = ""
    private var mobileLifecycleGeneration = 0
    private var mobileWasBackgrounded = false
    var mobileCloudSelectionKey: String { mobileCloudAccount + "|" + mobileCloudOrganization }
    var mobileScopeIsCurrent: Bool { mobileCloudSelectionKey == mobileRuntimeScope }
    var mobileCloudSelectionGeneration = 0
    #endif
    let client = GoClient.shared
    let vpn = VPNController()
    @Published private(set) var deviceChat = DeviceChatModel(session: 0)
    private var session: UInt64 = 0
    var deviceSession: UInt64 { session }
    private var logStream: UInt64 = 0
    private var cameraStream: UInt64 = 0
    private var cameraWallVisible = false
    private var cameraPreviewLimit: Int?
    private var cameraBatch: UInt64 = 0
    private var cameraRecoveryGeneration: UInt64 = 0
    private var starting = false
    private var shuttingDown = false
    let cleanup = AsyncActions()

    func start() async {
        guard !initialized, !starting, ProcessInfo.processInfo.environment["XCTestConfigurationFilePath"] == nil else { return }
        starting = true
        defer { starting = false }
        do {
            #if os(iOS)
            try await client.initializeMobile()
            try await client.setMobileState(active: false, account: "", organization: "")
            #else
            guard let cli = Bundle.main.url(forAuxiliaryExecutable: "wendy") else {
                throw WendyError(message: "The bundled Wendy CLI is missing. Rebuild the app with Scripts/build.sh.")
            }
            try await client.initialize(cliPath: cli.path)
            #endif
            initialized = true
            await refreshAccount()
            await refreshNearby()
            if account?.signedIn == true { await refreshCloud() }
        } catch { if !Task.isCancelled { alertFailure = WendyError(error) } }
    }

    /// Polling and account refreshes share the app task's lifetime.
    func observeEvents() async {
        guard initialized else { return }
        let refreshes = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        async let polling: Void = pollEvents(refreshes.continuation)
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
        await polling
    }

    private func pollEvents(_ refreshes: AsyncStream<Void>.Continuation) async {
        defer { refreshes.finish() }
        while !Task.isCancelled && !shuttingDown {
            do {
                for event in try await client.poll() {
                    try Task.checkCancellation()
                    guard !shuttingDown else { return }
                    receive(event, refreshes: refreshes)
                }
                try await Task.sleep(for: .milliseconds(16))
            } catch {
                if !Task.isCancelled && !shuttingDown { alertFailure = WendyError(error) }
                return
            }
        }
    }

    func refreshAccount() async {
        guard initialized else { return }
        do { account = try await client.account(); accountError = nil }
        catch { if !Task.isCancelled { accountError = WendyError(error) } }
    }

    func refreshNearby(
        automatic: Bool = false,
        load: () async throws -> (devices: [Device], warning: WendyError?) = { try await GoClient.shared.nearbyInventory() }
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
    func refreshCloud(load: () async throws -> [Device]) async -> Bool {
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

    func connect(_ device: Device, forgetIdentity: Bool = false, force: Bool = false, loadApps: Bool = true) async {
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
            selectedLiteModes.removeAll()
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

    func retryConnection(_ device: Device) async {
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

    private func recordExperience(_ title: String, symbol: String, device: Device) {
        if let recent = experienceEvents.first,
           recent.deviceID == device.id && recent.title == title && Date.now.timeIntervalSince(recent.date) < 60 { return }
        experienceEvents.insert(ExperienceEvent(deviceID: device.id, deviceName: device.title, title: title, symbol: symbol), at: 0)
        experienceEvents = Array(experienceEvents.prefix(100))
    }

    /// The visible app owns this loop; backgrounding cancels reads and retries.
    /// Trust, sign-in, and permission failures always remain explicit decisions.
    func maintainExperience() async {
        let observer = UUID()
        experienceObserver = observer
        defer { if experienceObserver == observer { experienceObserver = nil } }
        var failures = 0
        var lastDiscovery = Date.distantPast
        while !Task.isCancelled && initialized && experienceObserver == observer {
            let retrying = detailError.map(ConnectionRecovery.canRetry) == true
            let delay = retrying ? min(10, pow(2, Double(min(failures + 1, 4)))) : Double(Self.refreshSeconds)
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

    func refreshDetails(loadApps: Bool = true) async {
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
        await refreshCameras(for: capturedSession)
    }

    private func refreshCameras(for capturedSession: UInt64, confirmingLiteInventory: Bool = false) async {
        guard session == capturedSession, selectedDeviceReady, !Task.isCancelled else { return }
        cameraRevision &+= 1
        let revision = cameraRevision
        let liteRead = isMobileLite
        if liteRead { liteCameraRequest = revision }
        defer {
            if liteCameraRequest == revision { liteCameraRequest = nil }
        }
        do {
            let result = try await loadDeviceCameras()
            guard session == capturedSession, selectedDeviceReady, !Task.isCancelled else { return }
            let superseded = liteRead && revision != cameraRevision
            // A newer request may fail or be cancelled. Keep the newest
            // successful inventory, including removal of an existing camera.
            if superseded && revision <= publishedCameraRevision { return }
            if liteRead && camerasInitialLoading && result.isEmpty && (!confirmingLiteInventory || superseded) {
                // Early Lite manifests can omit video. Confirm an empty
                // first list on the visible wall's delayed check.
                return
            }
            publishedCameraRevision = revision
            cameras = result
            let previousWall = liteRead ? cameraWallFeeds : []
            var previous = Dictionary(uniqueKeysWithValues: cameraFeeds.map { ($0.camera.id, $0) })
            let updated = cameras.map { camera in
                if let feed = previous[camera.id], feed.reuse(for: camera) {
                    previous.removeValue(forKey: camera.id)
                    return feed
                }
                return CameraFeed(camera: camera)
            }
            for removed in previous.values { pauseCamera(removed, manually: false) }
            cameraFeeds = updated
            applyCameraOrder()
            if liteRead {
                // Keep a live or deliberately selected mode when the preferred
                // channel changes. A real user pause belongs to the input.
                let current = Set(updated.map(\.id))
                var choices: [UInt32: UUID] = [:]
                var paused: Set<UInt32> = []
                for feed in previousWall {
                    guard let input = feed.camera.liteInput else { continue }
                    if feed.manuallyPaused { paused.insert(input) }
                    // Even a decoder failure may still own a subscription.
                    if current.contains(feed.id), feed.stream != 0 || feed.manuallyPaused || selectedLiteModes[input] == feed.id {
                        choices[input] = feed.id
                    }
                }
                selectedLiteModes = choices
                for feed in cameraWallFeeds {
                    if let input = feed.camera.liteInput, paused.contains(input), !feed.manuallyPaused {
                        pauseCamera(feed)
                    }
                }
            }
            // A cancelled refresh publishes no warning of its own.
            if !liteRead || revision > cameraErrorRevision { camerasError = nil }
            camerasReadSession = capturedSession
            if cameraWallVisible { await playCameras() }
        } catch {
            guard session == capturedSession, selectedDeviceReady, !Task.isCancelled else { return }
            if liteRead && revision != cameraRevision { return }
            cameraErrorRevision = revision
            camerasErrorFailure = WendyError(error)
            camerasReadSession = capturedSession
        }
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

    func selectCameraMode(_ next: CameraFeed, replacing previous: CameraFeed) async {
        guard isMobileLite, cameraWallVisible, let input = previous.camera.liteInput,
              next !== previous, next.camera.liteInput == input,
              cameraWallFeeds.contains(where: { $0 === previous }),
              cameraFeeds.contains(where: { $0 === next }) else { return }
        let generation = cameraRecoveryGeneration
        let stream = previous.stream
        // Publish the choice before suspension so an intervening refresh can
        // fall back if it disappears. Switching is not a user pause.
        selectedLiteModes[input] = next.id
        previous.pause()
        previous.allowAutoplay()
        next.allowAutoplay()
        if stream != 0 {
            try? await client.stopCamera(id: previous.camera.id, stream: stream, session: session)
        }
        guard !Task.isCancelled, cameraWallVisible, generation == cameraRecoveryGeneration,
              selectedLiteModes[input] == next.id else { return }
        await playCameras()
    }

    func showCameraWall(limit: Int? = nil) async {
        let opening = !cameraWallVisible
        cameraWallVisible = true
        cameraPreviewLimit = limit
        if opening {
            // Reopening the same Lite device reuses its connection. An empty
            // list from the previous visit still needs a fresh check.
            if isMobileLite && cameras.isEmpty && camerasErrorFailure == nil && camerasReadSession == session {
                camerasReadSession = nil
            }
            for feed in cameraWallFeeds.prefix(limit ?? cameraFeeds.count) { feed.allowAutoplay() }
        }
        cameraRecoveryGeneration &+= 1
        let generation = cameraRecoveryGeneration
        let wallSession = session
        let retryInterval = Duration.seconds(2)
        // A Lite camera can appear several seconds after the other sensors.
        // Keep checking during the first normal refresh interval, including
        // time spent waiting on slow reads. A genuinely empty wall then
        // returns to the regular poll.
        let discoveryDeadline = ContinuousClock.now + .seconds(Self.refreshSeconds)
        await playCameras()
        // The camera wall's view task owns retries and cancels on dismissal.
        while !Task.isCancelled {
            let remaining = ContinuousClock.now.duration(to: discoveryDeadline)
            let delay = isMobileLite && camerasInitialLoading && remaining > .zero ? min(remaining, retryInterval) : retryInterval
            do { try await Task.sleep(for: delay) } catch { return }
            guard cameraWallVisible, cameraRecoveryGeneration == generation else { return }
            if session == wallSession && isMobileLite && camerasInitialLoading && liteCameraRequest == nil {
                let lastCheck = ContinuousClock.now >= discoveryDeadline
                await refreshCameras(for: wallSession, confirmingLiteInventory: lastCheck)
                continue
            }
            let expectedSession = session
            for feed in cameraWallFeeds.prefix(cameraPreviewLimit ?? cameraFeeds.count) where feed.shouldAutoStart(at: Date()) {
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
        for feed in cameraWallFeeds.prefix(cameraPreviewLimit ?? cameraFeeds.count) {
            guard cameraWallVisible, cameraBatch == batch, session == currentSession, !Task.isCancelled else { return }
            if !feed.running && !feed.manuallyPaused { await playCamera(feed) }
        }
    }

    func playCamera(_ feed: CameraFeed, inline: Bool = false) async {
        _ = await playOwnedCamera(feed, inline: inline)
    }

    /// A presenting view may replace another view's stream. Return its token so
    /// dismissal cleanup cannot stop the newer owner's camera subscription.
    func playOwnedCamera(_ feed: CameraFeed, inline: Bool = false) async -> UInt64 {
        guard connected != nil, (cameraWallVisible || inline),
              (inline ? cameraFeeds : cameraWallFeeds).contains(where: { $0 === feed }) else { return 0 }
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

    func pauseCamera(_ feed: CameraFeed, manually: Bool = true) {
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

    func signIn(development: Bool = false) async {
        guard !signingIn else { return }
        signingIn = true
        do { try await client.login(development: development) }
        catch { signingIn = false; if !Task.isCancelled { alertFailure = WendyError(error) } }
    }

    func cancelLogin() async {
        do { try await client.cancelLogin(); signingIn = false; loginURL = nil }
        catch { if !Task.isCancelled { alertFailure = WendyError(error) } }
    }

    func enableVPN() async {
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

    func disableVPN() async {
        guard !vpnUpdating else { return }
        vpnError = nil
        vpnUpdating = true
        defer { vpnUpdating = false }
        do { try await vpn.stop(); try await client.stopVPN() }
        catch { if !Task.isCancelled { vpnErrorFailure = WendyError(error) } }
    }

    func shutdown() async {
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
        case .loginDone:
            signingIn = false; loginURL = nil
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
        // Owned by the root scene, independently of the selected device pane.
        func runMobileMesh(active: Bool, paused: (() -> Void)? = nil) async {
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
