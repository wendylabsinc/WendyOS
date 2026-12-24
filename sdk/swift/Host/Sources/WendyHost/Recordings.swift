@_spiOnly import CWendyHost
import Foundation
import Synchronization

/// Retain this owner while using a downloaded video. The last reference
/// removes the temporary files, including when a transfer is cancelled.
public final class RecordingFiles: Sendable {
    private let urls = Mutex<[URL]>([])
    /// Creates an empty file owner for a snapshot without downloaded media.
    public init() {}

    func adopt(_ source: URL, extension suffix: String = "mp4") throws -> URL {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("wendy-data-\(UUID().uuidString).\(suffix)")
        try FileManager.default.moveItem(at: source, to: url)
        urls.withLock { $0.append(url) }
        return url
    }

    deinit {
        for url in urls.withLock({ $0 }) { try? FileManager.default.removeItem(at: url) }
    }
}

/// A saved or active episode returned by the gallery or recording commands.
public struct RecordingEpisode: Identifiable, Equatable, Sendable {
    /// A media descriptor inside an episode.
    public struct Media: Codable, Equatable, Sendable {
        /// Episode-relative file path and the media type reported by the device.
        public let path, mediaType: String
        /// Describes a media file in the episode without downloading it.
        public init(path: String, mediaType: String) {
            self.path = path
            self.mediaType = mediaType
        }
        enum CodingKeys: String, CodingKey { case path; case mediaType = "media_type" }
    }

    /// Episode identifier, display name and device-reported recording state.
    public let id, name, state: String
    /// Start time of this recording.
    public let started: Date
    /// Reported size in bytes.
    public let bytes: Int64
    /// Media descriptors when supplied by the gallery. A nil value means the inventory is
    /// unavailable.
    public var mediaFiles: [Media]?

    /// Creates a recording summary with optional file descriptors.
    public init(id: String, name: String, state: String, started: Date, bytes: Int64, mediaFiles: [Media]? = nil) {
        self.id = id
        self.name = name
        self.state = state
        self.started = started
        self.bytes = bytes
        self.mediaFiles = mediaFiles
    }
}

/// Gallery classification and detection labels for an episode.
public struct RecordingMetadata: Decodable, Sendable {
    /// Detection types and labels supplied for filtering.
    public let types, labels: [String]
    /// Whether the device reports that the metadata is complete.
    public let complete: Bool
    /// Whether visual media was found, or nil if the query supplied no classification.
    public let hasVisualMedia: Bool?
    /// Kinds of recorded content, when supplied.
    public let contentKinds: [String]?
}

/// A lightweight preview. Keep this value alive until playback finishes.
public struct RecordingPreview: Sendable {
    /// Owner of the downloaded preview file.
    public let files: RecordingFiles
    /// Local preview movie when one is available.
    public let video: URL?
    /// Highest temperature in degrees Celsius, when reported.
    public let maximumCelsius: Double?
    /// Preview duration in seconds.
    public let duration: TimeInterval
}

/// A recording matched to an inbox notification. Retain it for the lifetime of playback.
public struct NotificationRecording: Sendable {
    /// Recording metadata returned with the notification video.
    public struct Details: Decodable, Sendable {
        /// The matched episode’s identifier, name and recording state.
        public let id, name, state: String
        /// Episode start time in seconds since the Unix epoch.
        public let started: TimeInterval
        /// Size of the matched recording in bytes.
        public let bytes: Int64
        /// Matched preview duration in seconds.
        public let duration: TimeInterval
        /// Highest reported temperature in degrees Celsius.
        public let maximumCelsius: Double?
        /// Optional lookup diagnostics. Timing keys ending in Seconds are durations. Other keys can
        /// report counts or byte totals.
        public let timings: [String: Double]?
    }

    /// Metadata for the matched episode.
    public let details: Details
    /// Owner of the temporary notification movie.
    public let files: RecordingFiles
    /// Temporary file URL for the matched recording.
    public let video: URL
}

/// An account-scoped inbox entry with optional routing and recording identifiers.
public struct InboxNotification: Identifiable, Equatable, Sendable {
    /// Notification identifier within its organization.
    public let id: String
    /// Creation time used when locating the corresponding recording.
    public let date: Date
    /// Display text and routing fields. Optional routing fields are empty when absent.
    public var title, body, organizationID, deepLink, recordingEventID, recordingCampaign: String

    /// Creates an inbox entry with optional deep-link and recording information.
    public init(id: String, date: Date, title: String, body: String, organizationID: String = "",
                deepLink: String = "", recordingEventID: String = "", recordingCampaign: String = "") {
        self.id = id
        self.date = date
        self.title = title
        self.body = body
        self.organizationID = organizationID
        self.deepLink = deepLink
        self.recordingEventID = recordingEventID
        self.recordingCampaign = recordingCampaign
    }
}

extension HostSession {
    private static let inboxQueue = DispatchQueue(label: "dev.wendy.inbox", qos: .utility)
    private static let videoQueue = DispatchQueue(label: "dev.wendy.notification.video", qos: .userInitiated)
    private static let galleryQueue = DispatchQueue(label: "dev.wendy.gallery", qos: .userInitiated, attributes: .concurrent)
    private static let metadataQueue = DispatchQueue(label: "dev.wendy.gallery.metadata", qos: .utility, attributes: .concurrent)
    // Limit parallel video downloads independently of device commands and event polling.
    private static let previewQueues = (0..<2).map { DispatchQueue(label: "dev.wendy.gallery.preview.\($0)", qos: .utility) }

    /// Fetches notifications for the supplied account context.
    public func notificationInbox(account: String) async throws -> [InboxNotification] {
        try await BlockingWork.run(on: Self.inboxQueue) {
            try Self.withCString(account) { try Self.readInbox(WDInbox($0)) }
        }
    }

    /// Looks up one notification in its original account and organization. Throws when the item is
    /// no longer available.
    public func notification(account: String, organization: String, id: String) async throws -> InboxNotification {
        try await BlockingWork.run(on: Self.inboxQueue) {
            let rows = try Self.withCString(account) { account in
                try Self.withCString(organization) { organization in
                    try Self.withCString(id) { try Self.readInbox(WDNotification(account, organization, $0)) }
                }
            }
            guard rows.count == 1, let row = rows.first else {
                throw WendyError(message: "This notification is no longer available.")
            }
            return row
        }
    }

    private static func readInbox(_ result: UnsafeMutablePointer<WDInboxResult>?) throws -> [InboxNotification] {
        guard let result else { throw WendyError(message: "Missing notification inbox response.") }
        defer { WDInboxFree(result) }
        try check(result.pointee.status)
        return try NativeBuffer.checked(start: result.pointee.items, count: result.pointee.count).map {
            InboxNotification(id: string($0.id), date: Date(timeIntervalSince1970: $0.created_at),
                              title: string($0.title), body: string($0.body),
                              organizationID: string($0.organization_id), deepLink: string($0.deep_link),
                              recordingEventID: string($0.recording_event_id), recordingCampaign: string($0.recording_campaign))
        }
    }

    /// Lists episodes for a gallery device without switching the primary connection.
    public func recordingEpisodes(device: DiscoveredDevice) async throws -> [RecordingEpisode] {
        try await BlockingWork.run(on: Self.galleryQueue) {
            guard let result = Self.withCString(device.selector, { WDVisualEpisodesAt($0, device.requiresMTLS ? 1 : 0) }) else {
                throw WendyError(message: "Missing episode list.")
            }
            defer { WDVisualEpisodesFree(result) }
            try Self.check(result.pointee.status)
            return try NativeBuffer.checked(start: result.pointee.items, count: result.pointee.count).map { row in
                let media = row.media_files_json.flatMap { json in
                    try? JSONDecoder().decode([RecordingEpisode.Media].self, from: Data(String(cString: json).utf8))
                }
                return RecordingEpisode(id: Self.string(row.id), name: Self.string(row.name), state: Self.string(row.state),
                                        started: Date(timeIntervalSince1970: Double(row.started_ns) / 1e9),
                                        bytes: row.size_bytes, mediaFiles: media)
            }
        }
    }

    /// Reads the episode’s gallery metadata. Use `mediaOnly` for media classification when
    /// detection labels are unnecessary.
    public func recordingMetadata(device: DiscoveredDevice, episode: String, mediaOnly: Bool = false) async throws -> RecordingMetadata {
        try await BlockingWork.run(on: Self.metadataQueue) {
            let response = Self.withCString(device.selector) { selector in
                Self.withCString(episode) {
                    mediaOnly ? WDGalleryMediaAt(selector, device.requiresMTLS ? 1 : 0, $0)
                        : WDGalleryMetadataAt(selector, device.requiresMTLS ? 1 : 0, $0)
                }
            }
            guard let result = response else { throw WendyError(message: "Recording details unavailable.") }
            defer { WDGalleryMetadataFree(result) }
            try Self.check(result.pointee.status)
            return try JSONDecoder().decode(RecordingMetadata.self, from: Data(Self.string(result.pointee.json).utf8))
        }
    }

    /// Downloads the available preview and temperature summary for an episode. A successful
    /// response can have no movie.
    public func recordingPreview(device: DiscoveredDevice, episode: String) async throws -> RecordingPreview {
        let index = (device.selector + "/" + episode).utf8.reduce(0) { ($0 + Int($1)) % Self.previewQueues.count }
        return try await BlockingWork.run(on: Self.previewQueues[index]) {
            let response = Self.withCString(device.selector) { selector in
                Self.withCString(episode) { WDVisualPreviewAt(selector, device.requiresMTLS ? 1 : 0, $0) }
            }
            guard let result = response else { throw WendyError(message: "Preview unavailable.") }
            defer { WDVisualPreviewFree(result) }
            try Self.check(result.pointee.status)
            let files = RecordingFiles()
            let path = Self.string(result.pointee.local_path)
            let video = path.isEmpty ? nil : try files.adopt(NativeBuffer.file(result.pointee.local_path))
            return RecordingPreview(files: files, video: video,
                                    maximumCelsius: result.pointee.has_maximum != 0 ? result.pointee.maximum_celsius : nil,
                                    duration: result.pointee.duration)
        }
    }

    /// Finds the recording associated with an event near its notification date. Supply a known
    /// episode ID as a hint. Returns nil while no matching recording is available.
    public func notificationRecording(device: DiscoveredDevice, campaign: String, eventID: String,
                                      date: Date, episodeHint: String = "") async throws -> NotificationRecording? {
        try await BlockingWork.run(on: Self.videoQueue) {
            let response = Self.withCString(device.selector) { selector in
                Self.withCString(campaign) { campaign in
                    Self.withCString(eventID) { eventID in
                        Self.withCString(episodeHint) {
                            WDNotificationVideoNear(selector, device.requiresMTLS ? 1 : 0, campaign, eventID, date.timeIntervalSince1970, $0)
                        }
                    }
                }
            }
            guard let result = response else { throw WendyError(message: "Recording response unavailable.") }
            defer { WDNotificationVideoFree(result) }
            try Self.check(result.pointee.status)
            guard let json = result.pointee.json else { return nil }
            let details = try JSONDecoder().decode(NotificationRecording.Details.self, from: Data(String(cString: json).utf8))
            let files = RecordingFiles()
            let video = try files.adopt(NativeBuffer.file(result.pointee.local_path))
            return NotificationRecording(details: details, files: files, video: video)
        }
    }
}
