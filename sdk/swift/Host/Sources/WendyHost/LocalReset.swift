@_spiOnly import CWendyHost

/// An identity check for a proposed local enrollment reset. Keep the original plan through user
/// confirmation.
public struct LocalResetPlan: Equatable, Sendable {
    /// The enrollment identity selected for removal.
    public let principal: String
    /// The identity fingerprint to confirm before resetting.
    public let fingerprint: String
}

/// The reported outcome of a local reset. Inspect both the completion flag and warning.
public struct LocalResetOutcome: Sendable {
    /// Whether the host confirmed completion. A false value can require checking device state
    /// before retrying.
    public let completed: Bool
    /// Additional diagnostic text, including warnings after completion.
    public let warning: String?

    /// Describes the outcome without issuing another reset.
    public init(completed: Bool, warning: String?) {
        self.completed = completed
        self.warning = warning
    }
}

extension HostSession {
    /// Checks whether the selected device supports a reset and reads its current enrollment
    /// identity.
    public func prepareLocalReset(session: UInt64, account: String, organization: String, device: String) async throws -> LocalResetPlan {
        try await perform {
            let strings = NativeStrings()
            defer { withExtendedLifetime(strings) {} }
            guard let result = WDPrepareLocalReset(session, try strings.add(account), try strings.add(organization), try strings.add(device)) else {
                throw WendyError(message: "Could not check reset support.")
            }
            defer { WDLocalResetFree(result) }
            try Self.check(result.pointee.status)
            return LocalResetPlan(principal: Self.string(result.pointee.principal), fingerprint: Self.string(result.pointee.fingerprint))
        }
    }

    /// Clears local enrollment on the confirmed device. Pass the unchanged plan and original
    /// account, organization and device after user confirmation. This leaves cloud records in
    /// place.
    public func resetLocalEnrollment(session: UInt64, account: String, organization: String, device: String, plan: LocalResetPlan) async throws -> LocalResetOutcome {
        try await perform {
            let strings = NativeStrings()
            defer { withExtendedLifetime(strings) {} }
            guard let result = WDResetLocalEnrollment(session, try strings.add(account), try strings.add(organization), try strings.add(device), try strings.add(plan.principal), try strings.add(plan.fingerprint)) else {
                throw WendyError(message: "Reset was not confirmed. Check nearby setup before trying again.")
            }
            defer { WDLocalResetFree(result) }
            let message = Self.string(result.pointee.status.message)
            return LocalResetOutcome(completed: result.pointee.completed != 0, warning: message.isEmpty ? nil : message)
        }
    }
}
