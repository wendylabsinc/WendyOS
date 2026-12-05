import Foundation

/// Private commands expose their real streams to the caller only.
public enum WendyProcessRecording: Sendable { case publicCommand, privateCommand }

package struct WendyOwnedCommand: Codable {
    package let arguments: [String]
    package let timeoutSeconds: Int

    package init(arguments: [String], timeoutSeconds: Int) {
        self.arguments = arguments
        self.timeoutSeconds = timeoutSeconds
    }
}

package struct WendyOwnedExit: Codable {
    package let pid, code, signal: Int32
    package let timedOut: Bool
    package let descendantCleanupRequired: Bool?
    package let descendantCleanupRequiredAfterLeaderInterrupt: Bool?

    package init(
        pid: Int32,
        code: Int32,
        signal: Int32,
        timedOut: Bool,
        descendantCleanupRequired: Bool? = nil,
        descendantCleanupRequiredAfterLeaderInterrupt: Bool? = nil
    ) {
        self.pid = pid
        self.code = code
        self.signal = signal
        self.timedOut = timedOut
        self.descendantCleanupRequired = descendantCleanupRequired
        self.descendantCleanupRequiredAfterLeaderInterrupt =
            descendantCleanupRequiredAfterLeaderInterrupt
    }
}

public enum WendyOwnedProcessError: Error {
    case unsupportedMachine, invalidArguments, runnerUnavailable, supervisionFailed
    case invalidUTF8(stream: String, code: Int32, signal: Int32, timedOut: Bool)
}
