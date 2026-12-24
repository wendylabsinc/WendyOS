#if WENDY_COMPANION_SDK
internal import CWendyHost
#endif
import Foundation
@_spi(Bridge) import WendyHost

// App-specific operations extend the SDK session and share its request queue.
public typealias GoClient = HostSession
#if !WENDY_COMPANION_SDK
public typealias WendyError = WendyHost.WendyError
public typealias FailureCode = WendyHost.FailureCode
public typealias FailureRemedy = WendyHost.FailureRemedy
public typealias BlockingWork = WendyHost.BlockingWork
public typealias BridgeEvent = WendyHost.BridgeEvent
public typealias DeviceTransport = WendyHost.DeviceTransport
public typealias AppState = WendyHost.AppState
public typealias DeviceConnection = WendyHost.DeviceConnection
public typealias Device = WendyHost.DiscoveredDevice
public typealias DiscoveredDevice = WendyHost.DiscoveredDevice
public typealias DeviceApp = WendyHost.DeviceApp
public typealias Camera = WendyHost.HostCamera
public typealias HostCamera = WendyHost.HostCamera
public typealias CloudAccount = WendyHost.CloudAccount
public typealias SavedAccount = WendyHost.SavedAccount
public typealias ThermalCameraFrame = WendyHost.ThermalCameraFrame
public typealias LogEntry = WendyHost.LogEntry
public typealias LogLevel = WendyHost.LogLevel
#endif

extension DiscoveredDevice {
    public var title: String { name.isEmpty ? selector : DeviceDisplayName.title(name) }
}

extension GoClient {
    #if os(iOS)
        /// Opens the protected profile shared by the app and its packet tunnel.
        ///
        /// Set `WendyProfileAccessGroup` in Info.plist to an entitled App Group.
        /// Call this before discovery when managing a session without ``AppModel``.
        /// The operation fails if the shared container is unavailable.
        public func initializeMobile() async throws {
            try await initializeMobile(directory: nil)
        }

        func initializeMobile(directory override: URL?) async throws {
            try await perform {
                let directory: URL
                if let override {
                    directory = override
                } else {
                    let legacy = try FileManager.default.url(
                        for: .applicationSupportDirectory, in: .userDomainMask,
                        appropriateFor: nil, create: true
                    ).appendingPathComponent("Wendy", isDirectory: true)
                    guard let shared = WendyProfileConfiguration.directory else {
                        throw WendyError(message: "Wendy requires access to the shared app profile.")
                    }
                    directory = shared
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
    #endif
    func startVPN(routes: [VPNRouteSelection], gateway: String = "") async throws -> VPNConfiguration {
        try await perform {
            let strings = CStringStorage()
            defer { withExtendedLifetime(strings) {} }
            var inputs = routes.map { WDRouteInput(selector: strings.add($0.selector), name: strings.add($0.name)) }
            return try inputs.withUnsafeMutableBufferPointer { try Self.readVPN(WDStartVPN($0.baseAddress, $0.count, strings.add(gateway))) }
        }
    }
    func stopVPN() async throws { try await perform(unlessCancelled: false) { try Self.finish(WDStopVPN()) } }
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
}
struct VPNRouteSelection { let selector: String; let name: String }
