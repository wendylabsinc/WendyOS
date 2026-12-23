import Foundation

/// The installed and available releases for the device’s hardware.
public struct OSReleaseSnapshot: Decodable, Sendable {
    /// Hardware type used to select the release.
    public var deviceType: String
    /// Version currently reported by the device.
    public var installed: String
    /// Latest release found for this hardware.
    public var latest: String
    /// Artifact address to pass to the installer after the user approves an available update.
    public var artifactURL: String
    /// Explanation when the host cannot offer this release.
    public var blockedReason: String
    /// Whether this check found an update to offer.
    public var available: Bool
    /// Whether the device is already on the current release.
    public var current: Bool
}

/// Connection-local installation progress and persisted device health information.
public struct OSUpdateSnapshot: Decodable, Sendable {
    /// Progress for the update stream on this connection. Query persisted status after
    /// reconnecting.
    public struct Install: Decodable, Sendable {
        /// A local correlation ID. This is absent after a new connection and on older hosts.
        public var id: UUID?
        /// Whether the local installation stream is still active.
        public var active: Bool
        /// Receiving the install completion frame is distinct from post-boot verification.
        public var installed: Bool { !active && error.isEmpty && phase == "Installed" }

        /// Latest phase reported by the installer.
        public var phase: String
        /// Raw progress percentage. Use ``fraction`` to handle unknown or out-of-range values.
        public var percent: Int
        /// Whether installation reported that a restart is needed. Check the whole snapshot before
        /// offering restart.
        public var rebootRequired: Bool
        /// The latest installation error, or an empty string if none was reported.
        public var error: String
        /// Unix timestamp of the last known device result before this install began.
        public var baseline: Int64
        /// Progress from zero through one, or nil for an indeterminate update.
        public var fraction: Double? { (0...100).contains(percent) ? Double(percent) / 100 : nil }
    }

    /// The device’s persisted update outcome and optional engine information. Fields may be absent
    /// during a live install.
    public struct Status: Decodable, Sendable {
        /// The update engine’s current boot slot and pending work.
        public struct Engine: Decodable, Sendable {
            /// An update still tracked by the device’s installation engine.
            public struct Pending: Decodable, Sendable {
                /// Version pending installation or activation.
                public var artifactVersion: String?
                /// The engine’s phase for this pending update.
                public var phase: String?
            }

            /// Updater connector identified by the device.
            public var connector: String?
            /// Boot slot currently in use, if reported.
            public var currentSlot: String?
            /// An update awaiting completion or activation.
            public var pending: Pending?
        }

        /// One service checked by the device’s post-boot health gate.
        public struct Service: Decodable, Sendable {
            /// Name of the service unit checked during boot.
            public var unit: String?
            /// Service state at the time of the check.
            public var status: String?
            /// Explanation from the service check, if available.
            public var reason: String?
        }

        /// Whether the device reported a persisted boot result.
        public var hasResult: Bool?
        /// Device-provided outcome code. Use the verification methods to exclude older results.
        public var outcome: String?
        /// OS version before the reported update.
        public var oldOsVersion: String?
        /// Target version of the reported update. Verify it against the running version after
        /// reboot.
        public var newOsVersion: String?
        /// Unix seconds at which the device created the result, encoded as a decimal string.
        public var createdAtUnix: String?
        /// Unix seconds at which the health gate finalized the result, if available.
        public var finalizedAtUnix: String?
        /// Failure reported while restoring the previous release.
        public var rollbackError: String?
        /// Additional context for the reported device outcome.
        public var note: String?
        /// The engine’s current slot and any pending update.
        public var engineStatus: Engine?
        /// Results of individual post-boot service checks.
        public var services: [Service]?
        /// Creation time in Unix seconds, or zero when missing or malformed.
        public var timestamp: Int64 { Int64(createdAtUnix ?? "") ?? 0 }

        /// Checks for a terminal result newer than the supplied install baseline. A terminal result
        /// can also indicate rollback or failure.
        public func hasFinalResult(after baseline: Int64) -> Bool {
            guard hasResult == true && timestamp > baseline else { return false }
            switch outcome {
            case "OUTCOME_COMMITTED", "OUTCOME_ROLLED_BACK": return (Int64(finalizedAtUnix ?? "") ?? 0) > 0
            // The health gate never finalizes these; the device stays up on the slot it booted.
            case "OUTCOME_ROLLBACK_FAILED", "OUTCOME_COMMIT_FAILED": return true
            default: return false
            }
        }

        /// Checks for a newer committed result matching the installed version with no pending
        /// update. Use ``hasFinalResult(after:)`` separately to check health-gate finalization.
        public func verifies(_ install: Install, installedVersion: String?) -> Bool {
            hasResult == true && timestamp > install.baseline && outcome == "OUTCOME_COMMITTED" &&
                newOsVersion?.isEmpty == false && newOsVersion == installedVersion && engineStatus?.pending == nil
        }
    }

    /// The latest device result, which can predate this installation.
    public var status: Status
    /// Current connection’s installation state.
    public var install: Install
    /// Whether the host reports support for authenticated restart on this connection.
    public var restartSupported: Bool?
    /// Whether installation has finished and restart is still pending.
    public var awaitsRestart: Bool {
        guard !install.active else { return false }
        if let pending = status.engineStatus?.pending { return pending.phase == "installed" }
        return install.rebootRequired && status.timestamp <= install.baseline
    }

    /// Whether a restart is pending and the current connection supports requesting it.
    public var canRestart: Bool { awaitsRestart && restartSupported == true }
}
