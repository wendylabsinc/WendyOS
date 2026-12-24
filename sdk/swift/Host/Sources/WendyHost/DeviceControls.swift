@_spiOnly import CWendyHost
import Foundation

/// An input or output selected from a device’s current audio inventory.
public struct DeviceAudioEndpoint: Identifiable, Sendable {
    /// The independent default audio routes on the device.
    public enum Direction: Int32, Sendable {
        /// An audio capture endpoint.
        case microphone = 1
        /// An audio playback endpoint.
        case speaker = 2
    }

    /// Device-assigned endpoint ID. Refresh the inventory when hardware changes.
    public let id: UInt32
    /// The endpoint name and optional description. An empty description falls back to the name in
    /// the app.
    public let name, detail: String
    /// The audio route this endpoint can supply.
    public let direction: Direction
    /// Whether this endpoint was selected for its direction at the time of the query.
    public let isDefault: Bool
}

extension HostSession {
    /// Lists audio endpoints and the current defaults on the connected device.
    public func audioDevices(session: UInt64) async throws -> [DeviceAudioEndpoint] {
        try await perform {
            guard let p = WDAudioDevices(session) else { throw WendyError(message: "Missing audio devices.") }
            defer { WDAudioFree(p) }
            try Self.check(p.pointee.status)
            return try NativeBuffer.checked(start: p.pointee.devices, count: p.pointee.count).map {
                guard let direction = DeviceAudioEndpoint.Direction(rawValue: $0.direction) else {
                    throw WendyError(message: "Unknown audio endpoint direction.")
                }
                return DeviceAudioEndpoint(id: $0.id, name: Self.string($0.name), detail: Self.string($0.description), direction: direction, isDefault: $0.is_default != 0)
            }
        }
    }

    /// Selects the endpoint for its direction. Pass an endpoint from the same session’s inventory.
    public func setDefaultAudio(session: UInt64, device: DeviceAudioEndpoint) async throws {
        try await perform { try Self.finish(WDSetDefaultAudio(session, device.id, device.direction.rawValue)) }
    }
}

/// One temperature sample reported by a SensorLink device.
public struct SensorTemperature: Sendable {
    /// The sensor name reported with the measurement.
    public let name: String
    /// Temperature in degrees Celsius.
    public let celsius: Double
    /// Device-reported timestamp in microseconds. Use sequence numbers to distinguish repeated
    /// reads.
    public let timestampMicroseconds: UInt64
    /// The sensor’s sample sequence number.
    public let sequence: UInt32
}

extension HostSession {
    /// Reads a single temperature sample. Consecutive calls can return the same sequence.
    public func sensorTemperature(session: UInt64) async throws -> SensorTemperature {
        try await perform {
            guard let pointer = WDSensorTemperature(session) else {
                throw WendyError(message: "Missing SensorLink temperature result.")
            }
            defer { WDSensorTemperatureFree(pointer) }
            let value = pointer.pointee
            try Self.check(value.status)
            return SensorTemperature(
                name: Self.string(value.name), celsius: value.celsius,
                timestampMicroseconds: value.timestamp_us, sequence: value.sequence
            )
        }
    }
}

/// A device-specific integer setting and its reported range.
public struct CameraControl: Sendable, Identifiable {
    /// The exact key accepted by the device when changing this control.
    public let name: String
    /// Current device value.
    public let value: Int32
    /// Inclusive lower bound reported by the device.
    public let minimum: Int32
    /// Inclusive upper bound reported by the device.
    public let maximum: Int32
    /// The reported increment between permitted values.
    public let step: Int32
    /// Whether the device allows this control to be changed.
    public let mutable: Bool
    /// The control’s name, unique within the camera.
    public var id: String { name }
}

extension HostSession {
    /// Lists camera settings or applies a change and returns the refreshed list.
    ///
    /// Omit `name` for a read. To write, pass the exact name of a mutable control and a value
    /// within its supported range and step.
    public func cameraControls(camera: HostCamera, session: UInt64, name: String = "", value: Int32 = 0) async throws -> [CameraControl] {
        try await perform {
            try Self.withCString(camera.stableID) { stable in
                try Self.withCString(name) { key in
                    guard let p = WDCameraControls(session, camera.id, stable, key, value) else { throw WendyError(message: "Missing camera controls") }
                    defer { WDCameraControlsFree(p) }
                    try Self.check(p.pointee.status)
                    return try NativeBuffer.checked(start: p.pointee.items, count: p.pointee.count).map {
                        CameraControl(name: Self.string($0.name), value: $0.value, minimum: $0.minimum, maximum: $0.maximum, step: $0.step, mutable: $0.mutable != 0)
                    }
                }
            }
        }
    }
}

/// The Apple push environment matching the signed app’s provisioning profile.
public enum PushEnvironment: Int32, Sendable {
    /// Use the sandbox service for development signing.
    case development = 1
    /// Use the production service for distribution signing.
    case production = 2
}

extension HostSession {
    /// Registers or disables a device token for an account. Supply the raw APNs token bytes, app
    /// topic and matching push environment.
    public func pushRegistration(account: String, token: Data, topic: String, environment: PushEnvironment, enabled: Bool) async throws {
        try await perform {
            try Self.withCString(account) { account in
                try Self.withCString(topic) { topic in
                    try token.withUnsafeBytes { bytes in
                        try Self.finish(WDPushRegistration(account, UnsafeMutablePointer(mutating: bytes.bindMemory(to: UInt8.self).baseAddress), bytes.count, topic, environment.rawValue, enabled ? 1 : 0))
                    }
                }
            }
        }
    }
}
