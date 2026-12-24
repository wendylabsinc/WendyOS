#if WENDY_COMPANION_SDK
internal import CWendyHost
#endif
@_spi(Bridge) import WendyHost
import SwiftUI

struct DeviceWiFiSnapshot: Sendable {
    var connected = false
    var ssid = ""
    var wifiError = ""
    var scanError = ""
    var knownError = ""
    var networks: [DeviceWiFiNetwork] = []
    var known: [DeviceWiFiNetwork] = []
}

protocol DeviceWiFiTransport: Sendable {
    func create(selector: String, secure: Bool) -> UInt64
    func read(_ handle: UInt64, scan: Bool) async throws -> DeviceWiFiSnapshot
    func join(_ handle: UInt64, ssid: String, password: String, security: Int32, hidden: Bool) async throws
    func cancel(_ handle: UInt64)
    func close(_ handle: UInt64) async
}

/// A failed join and how far it got. Only a request the device never answered leaves its Wi-Fi in doubt.
struct DeviceWiFiJoinFailure: Error {
    /// Raw values are the backend's WiFiJoinOutcome.
    enum Stage: Int32 { case unconfirmed, notSent, rejected }
    let stage: Stage
    let underlying: any Error
}

/// A separate request queue and handle leave the interactive camera session alone.
struct DeviceWiFiBridge: DeviceWiFiTransport {
    private static let queue = DispatchQueue(label: "dev.wendy.wifi", qos: .userInitiated, attributes: .concurrent)
    func create(selector: String, secure: Bool) -> UInt64 {
        GoClient.withCString(selector) { WDDeviceWiFiCreate($0, secure ? 1 : 0) }
    }
    func read(_ handle: UInt64, scan: Bool) async throws -> DeviceWiFiSnapshot {
        try await BlockingWork.run(on: Self.queue) {
            guard let result = WDDeviceWiFiRead(handle, scan ? 1 : 0) else { throw WendyError(message: "Missing Wi-Fi settings.") }
            defer { WDDeviceWiFiSnapshotFree(result) }
            let value = result.pointee
            try GoClient.check(value.status)
            func networks(_ pointer: UnsafeMutablePointer<WDWiFiNetwork>?, _ count: Int) -> [DeviceWiFiNetwork] {
                UnsafeBufferPointer(start: pointer, count: count).map {
                    DeviceWiFiNetwork(ssid: GoClient.string($0.ssid), security: $0.security,
                        signal: $0.has_signal != 0 ? Int($0.signal) : nil,
                        known: $0.known != 0, connected: $0.connected != 0, priority: Int($0.priority))
                }
            }
            return DeviceWiFiSnapshot(connected: value.connected != 0, ssid: GoClient.string(value.ssid),
                wifiError: GoClient.string(value.wifi_error), scanError: GoClient.string(value.scan_error),
                knownError: GoClient.string(value.known_error), networks: networks(value.networks, value.network_count),
                known: networks(value.known, value.known_count))
        }
    }
    func join(_ handle: UInt64, ssid: String, password: String, security: Int32, hidden: Bool) async throws {
        try await BlockingWork.run(on: Self.queue) {
            try GoClient.withCString(ssid) { name in
                try GoClient.withCString(password) { secret in
                    var outcome: Int32 = 0
                    do { try GoClient.finish(WDDeviceWiFiJoin(handle, name, secret, security, hidden ? 1 : 0, &outcome)) }
                    catch { throw DeviceWiFiJoinFailure(stage: .init(rawValue: outcome) ?? .unconfirmed, underlying: error) }
                }
            }
        }
    }
    func cancel(_ handle: UInt64) { WDDeviceWiFiCancel(handle) }
    func close(_ handle: UInt64) async {
        _ = try? await BlockingWork.run(on: Self.queue, unlessCancelled: false) { WDDeviceWiFiClose(handle) }
    }
}

@MainActor
final class DeviceWiFiSettings: ObservableObject {
    @Published private(set) var snapshot: DeviceWiFiSnapshot?
    @Published private(set) var busy = false
    @Published private(set) var error: String?
    @Published private(set) var requestedSSID: String?
    @Published private(set) var isOpen = false
    private static let statusUnverified = "The device's current Wi-Fi connection could not be verified."
    private let client: any DeviceWiFiTransport
    private var handle: UInt64 = 0
    init(client: any DeviceWiFiTransport = DeviceWiFiBridge()) { self.client = client }

    var notice: String? {
        guard let requestedSSID else { return nil }
        guard let snapshot, snapshot.wifiError.isEmpty else { return "The Wi-Fi change has not been verified. Reconnect and check the network before trying again." }
        if snapshot.connected && snapshot.ssid == requestedSSID { return "Connected to \(requestedSSID)." }
        if snapshot.connected { return "Still connected to \(snapshot.ssid). The requested network has not been verified." }
        return "Waiting to confirm \(requestedSSID). Check the connection again before retrying."
    }
    /// The device takes a Wi-Fi change only after a status read that succeeded.
    var statusVerified: Bool { snapshot?.wifiError.isEmpty == true }
    /// A requested change stays in doubt until the device reports a connection again.
    /// Until then a refresh only checks the status; afterwards it rescans.
    var awaitingConfirmation: Bool { requestedSSID != nil && !(statusVerified && snapshot?.connected == true) }
    var networks: [DeviceWiFiNetwork] {
        guard let snapshot else { return [] }
        // Only a status that was read successfully says which network is connected.
        let connected = snapshot.wifiError.isEmpty && snapshot.connected ? snapshot.ssid : nil
        let saved = Dictionary(snapshot.known.map { ($0.ssid, $0) }, uniquingKeysWith: { first, _ in first })
        var rows = snapshot.networks.map {
            DeviceWiFiNetwork(ssid: $0.ssid, security: $0.security, signal: $0.signal,
                known: $0.known || saved[$0.ssid] != nil, connected: $0.ssid == connected,
                priority: saved[$0.ssid]?.priority ?? $0.priority)
        }
        let visible = Set(rows.map(\.ssid))
        rows += snapshot.known.filter { !visible.contains($0.ssid) }.map {
            DeviceWiFiNetwork(ssid: $0.ssid, security: $0.security, signal: $0.signal,
                known: true, connected: $0.ssid == connected, priority: $0.priority)
        }
        return Dictionary(grouping: rows.filter { !$0.ssid.isEmpty }, by: \.id).compactMap { _, group in
            group.max { ($0.signal ?? -1) < ($1.signal ?? -1) }
        }.sorted {
            if $0.connected != $1.connected { return $0.connected }
            return $0.ssid.localizedStandardCompare($1.ssid) == .orderedAscending
        }
    }
    /// The presenting view's task owns cleanup, including after a running C call drains.
    func run(selector: String, secure: Bool) async {
        await open(selector: selector, secure: secure)
        if isOpen, !Task.isCancelled {
            let dismissed = AsyncCallback<Void>()
            _ = try? await dismissed.value()
        }
        await close()
    }
    func open(selector: String, secure: Bool) async {
        guard handle == 0, !Task.isCancelled else { return }
        handle = client.create(selector: selector, secure: secure)
        isOpen = handle != 0
        guard isOpen else { error = "Wi-Fi settings are unavailable for this session."; return }
        await refresh(scan: true)
    }
    func refresh(scan: Bool) async {
        guard isOpen, handle != 0, !busy, !Task.isCancelled else { return }
        let current = handle
        busy = true
        defer { if handle == current { busy = false } }
        do { try await read(current, scan: scan) }
        catch {
            if isOpen, handle == current, !Task.isCancelled {
                self.error = errorMessage(error)
                snapshot?.wifiError = Self.statusUnverified
            }
        }
    }
    private func read(_ current: UInt64, scan: Bool) async throws {
        var value = try await client.read(current, scan: scan)
        guard isOpen, handle == current, !Task.isCancelled else { throw CancellationError() }
        if !scan, let previous = snapshot {
            value.networks = previous.networks; value.known = previous.known
            value.scanError = previous.scanError; value.knownError = previous.knownError
        }
        snapshot = value
        error = nil
    }
    func join(ssid: String, password: String, security: Int32, hidden: Bool) async throws {
        guard isOpen, handle != 0, !busy, !Task.isCancelled else { throw CancellationError() }
        // Reconnecting is a read's job. Without one the device takes no change, so nothing is requested.
        guard statusVerified else { throw WendyError(message: "Check the device's Wi-Fi connection before changing networks.") }
        let current = handle
        let earlierRequest = requestedSSID
        busy = true; error = nil; requestedSSID = ssid
        // Never use pre-request status as confirmation of this mutation.
        snapshot?.wifiError = "The new connection has not been verified."
        defer { if handle == current { busy = false } }
        var failure: Error?
        var stage = DeviceWiFiJoinFailure.Stage.unconfirmed
        do { try await client.join(current, ssid: ssid, password: password, security: security, hidden: hidden) }
        catch let error as DeviceWiFiJoinFailure { failure = error.underlying; stage = error.stage }
        catch { failure = error }
        guard isOpen, handle == current, !Task.isCancelled else { throw CancellationError() }
        if let failure, stage == .notSent {
            // Nothing reached the device: its status and any earlier request stand.
            requestedSSID = earlierRequest; snapshot?.wifiError = ""
            error = errorMessage(failure)
            throw WendyError(message: errorMessage(failure))
        }
        // A lost reply can mean Wi-Fi changed. Read/reconnect, never replay Join.
        var statusRead = true
        do { try await read(current, scan: false) }
        catch { statusRead = false; failure = failure ?? error }
        guard isOpen, handle == current, !Task.isCancelled else { throw CancellationError() }
        if failure != nil, stage == .rejected {
            // The device answered: a status that already matched proves nothing, and nothing is left to confirm.
            requestedSSID = nil
            if !statusRead { snapshot?.wifiError = Self.statusUnverified }
        } else if let snapshot, snapshot.wifiError.isEmpty, snapshot.connected, snapshot.ssid == ssid { return }
        let message = failure.map(errorMessage) ?? notice ?? "The requested Wi-Fi network has not been verified."
        error = message
        throw WendyError(message: message)
    }
    /// Immediately invalidate replies, then cancel/drain only this settings handle.
    func close() async {
        let current = handle
        guard current != 0 else { return }
        handle = 0; isOpen = false; busy = false
        client.cancel(current)
        await client.close(current)
    }
    func cancel() {
        if handle != 0 { client.cancel(handle) }
        isOpen = false
    }
    private func errorMessage(_ error: Error) -> String { error.localizedDescription }
}

#if os(iOS)
/// Present as a sheet with an AppModel in the environment to manage a device’s Wi-Fi.
public struct DeviceWiFiSettingsSheet: View {
    public init(device: DiscoveredDevice) { self.device = device }

    let device: DiscoveredDevice
    @EnvironmentObject private var model: AppModel
    @Environment(\.dismiss) private var dismiss
    @Environment(\.scenePhase) private var scenePhase
    @StateObject private var settings = DeviceWiFiSettings()
    @State private var actions = AsyncActions()
    @State private var scope: String?
    @State private var joining: WiFiSelection?
    private struct WiFiSelection: Identifiable {
        let id = UUID()
        var network: DeviceWiFiNetwork?
    }
    private var current: Bool {
        settings.isOpen && model.mobileScopeIsCurrent && scope == model.mobileCloudSelectionKey && scenePhase == .active
    }
    public var body: some View {
        NavigationStack {
            Form {
                Section {
                    LabeledContent("Device", value: device.title)
                    if let value = settings.snapshot, value.wifiError.isEmpty {
                        LabeledContent("Connected network", value: value.connected ? value.ssid : "Not connected")
                    }
                    if let notice = settings.notice { Text(notice).foregroundStyle(.secondary) }
                    if let error = settings.error { FailureNote(message: error) }
                    if settings.busy { ProgressView(settings.awaitingConfirmation ? "Checking connection…" : "Loading Wi-Fi…") }
                }
                if let snapshot = settings.snapshot {
                    Section("Networks") {
                        if !snapshot.wifiError.isEmpty { FailureNote(message: snapshot.wifiError) }
                        if !snapshot.scanError.isEmpty { FailureNote(message: snapshot.scanError) }
                        if !snapshot.knownError.isEmpty { FailureNote(message: snapshot.knownError) }
                        ForEach(settings.networks) { network in
                            Button { joining = WiFiSelection(network: network) } label: {
                                HStack {
                                    Text(network.ssid).foregroundStyle(.primary)
                                    Spacer()
                                    if network.known { Text("Saved").foregroundStyle(.secondary) }
                                    if network.connected { Image(systemName: "checkmark") }
                                    else if network.security != 1 { Image(systemName: "lock.fill").foregroundStyle(.secondary) }
                                }
                            }.disabled(!current || settings.busy || !settings.statusVerified || network.connected)
                        }
                        Button("Join another network…") { joining = WiFiSelection() }
                            .disabled(!current || settings.busy || !settings.statusVerified)
                    }
                }
                Section {
                    Button(settings.awaitingConfirmation ? "Check connection" : "Refresh networks") {
                        actions.submit { await settings.refresh(scan: !settings.awaitingConfirmation) }
                    }.disabled(!current || settings.busy)
                } footer: { Text("Changes apply to \(device.title). Keep this app open and stay near the device while its Wi-Fi changes.") }
            }
            .navigationTitle("Wi-Fi")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .confirmationAction) { Button("Done") { settings.cancel(); dismiss() } } }
            .sheet(item: $joining) { target in
                WiFiJoinSheet(session: 0, deviceName: device.title, network: target.network, joined: {},
                    joinRequest: { ssid, password, security, hidden in
                        guard current else { throw CancellationError() }
                        try await settings.join(ssid: ssid, password: password, security: security, hidden: hidden)
                    }, sessionIsCurrent: { current })
            }
        }
        .task { await actions.run() }
        .task {
            scope = model.mobileCloudSelectionKey
            guard model.mobileScopeIsCurrent else { dismiss(); return }
            await settings.run(selector: device.selector, secure: device.requiresMTLS)
        }
        .onChange(of: model.mobileCloudSelectionKey) { _, _ in settings.cancel(); dismiss() }
        .onChange(of: scenePhase) { _, phase in
            if phase == .background { settings.cancel(); dismiss() }
        }
        .onDisappear { settings.cancel() }
    }
}
#endif
