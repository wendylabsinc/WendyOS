import WendyHost

typealias MobileRecordingKind = WendyHost.RecordingKind
typealias MobileRecordingEpisode = WendyHost.RecordingEntry
typealias MobileRecordingLibrary = WendyHost.RecordingLibrary
typealias MobileRecordingExport = WendyHost.RecordingExport
typealias MobileRecordingLoadMode = WendyHost.RecordingLoadMode

extension MobileRecordingEpisode {
    var trigger: String? { Self.triggerLabel(rawTrigger ?? "") }

    // Agents retain the actual event name in the trigger reason. Keep custom
    // events filterable even when the handoff has no predefined label for them.
    static func triggerLabel(_ reason: String) -> String? {
        let raw = reason.hasPrefix("event:") ? String(reason.dropFirst(6)) : reason
        let label = raw.replacingOccurrences(of: "_", with: " ")
            .replacingOccurrences(of: "-", with: " ").split(whereSeparator: \.isWhitespace).joined(separator: " ")
        switch label.lowercased() {
        case "": return nil
        case "person", "person detected": return "Person"
        case "door opened", "door open": return "Door opened"
        case "motion", "motion detected": return "Motion"
        case "schedule", "scheduled": return "Schedule"
        case "manual": return "Manual"
        case "loud sound", "loud sound detected": return "Loud sound"
        default: return label.prefix(1).uppercased() + label.dropFirst()
        }
    }
}

extension MobileRecordingLoadMode {
    static func playback(for kind: MobileRecordingKind?) -> Self { kind == .audio ? .audio : .full }
}
