@_spiOnly import CWendyHost
import Foundation

/// Severity from the device log. Unrecognized levels map to unknown.
public enum LogLevel: Int, CaseIterable, Sendable {
    /// Missing or unrecognized severity.
    case unknown
    /// Detailed execution tracing.
    case trace
    /// Diagnostic information intended for debugging.
    case debug
    /// Normal operational events.
    case info
    /// A condition that may require attention.
    case warning
    /// A reported operation failure.
    case error
    /// A failure the producer marked as fatal.
    case fatal
    init(_ value: WDLogLevel) { self = LogLevel(rawValue: Int(value.rawValue)) ?? .unknown }
}

/// One record delivered by a log subscription.
public struct LogEntry: Identifiable, Sendable {
    /// A new identifier for this local entry. Replaying the same log creates another ID.
    public let id = UUID()
    /// Device-supplied log timestamp in nanoseconds.
    public let timestampNanoseconds: UInt64
    /// The severity reported by the producer.
    public let level: LogLevel
    /// Log text without the structured timestamp or severity.
    public let body: String
    /// App associated with the record, if provided.
    public let app: String
    /// Service within the app, if provided.
    public let service: String

    /// Creates a log entry with a fresh local ID.
    public init(timestampNanoseconds: UInt64, level: LogLevel, body: String, app: String, service: String) {
        self.timestampNanoseconds = timestampNanoseconds
        self.level = level
        self.body = body
        self.app = app
        self.service = service
    }
}
