@_spiOnly import CWendyHost
import Foundation

/// The primary content classification reported for a saved recording.
public enum RecordingKind: String, Equatable, CaseIterable, Sendable {
    /// Several kinds of content in one episode.
    case mixed = "Mixed"
    /// Video content suitable for movie playback.
    case video = "Video"
    /// Audio content suitable for audio playback.
    case audio = "Audio"
    /// Recorded ROS messages.
    case rosbag = "ROS bag"
    /// A sequence or collection of images.
    case images = "Images"
    /// Samples organized as a dataset.
    case dataset = "Dataset"
    /// The kind is absent or unrecognized.
    case unknown = "Recording"

    /// Maps the agent’s lowercase kind to a content category. Unrecognized values map to unknown.
    public init(agentKind: String) {
        switch agentKind {
        case "mixed": self = .mixed
        case "video": self = .video
        case "audio": self = .audio
        case "rosbag": self = .rosbag
        case "images": self = .images
        case "dataset": self = .dataset
        default: self = .unknown
        }
    }
}

/// An entry in a device’s recording catalog. Check ``detailsLoaded`` before relying on optional
/// metadata for filtering.
public struct RecordingEntry: Identifiable, Equatable, Sendable {
    /// The episode identifier and display title. Use the identifier for playback and export.
    public let id, title: String
    /// Recording start time when known.
    public let started: Date?
    /// Reported size of the stored episode in bytes.
    public let bytes: Int64
    /// Recording length in seconds when known.
    public let duration: Double?
    /// Unformatted reason supplied by the device, including custom event names.
    public let rawTrigger: String?
    /// Content classification used to select a playback mode.
    public let kind: RecordingKind
    /// True for uploaded recordings, false for known local or unfinished uploads, and nil for
    /// unknown status.
    public let synced: Bool?
    /// Topic names reported in the recording details.
    public let topics: [String]
    /// Whether the detailed metadata was available for this entry.
    public var detailsLoaded = false
    /// The originating campaign name, if supplied.
    public var campaign: String?
    /// Opaque thumbnail descriptor. Pass it unchanged to
    /// ``HostSession/recordingThumbnail(device:episode:file:)``.
    public var previewFile: String?
    /// A subset of source or topic counts for a compact dataset or ROS preview.
    public var previewCounts: [UInt64] = []
    /// Maximum number of entries accepted by a single detail request.
    public static let detailBatchLimit = 64

    /// Creates a catalog entry. Supply duration in seconds and preserve the device’s raw trigger
    /// string.
    public init(id: String, title: String, started: Date?, bytes: Int64, duration: Double?, trigger: String?, kind: RecordingKind, synced: Bool?, topics: [String], detailsLoaded: Bool = false, campaign: String? = nil, previewFile: String? = nil, previewCounts: [UInt64] = []) {
        self.id = id
        self.title = title
        self.started = started
        self.bytes = bytes
        self.duration = duration
        self.rawTrigger = trigger
        self.kind = kind
        self.synced = synced
        self.topics = topics
        self.detailsLoaded = detailsLoaded
        self.campaign = campaign
        self.previewFile = previewFile
        self.previewCounts = previewCounts
    }
}

/// A snapshot of one device’s recording catalog and any warning returned with it.
public struct RecordingLibrary: Sendable {
    /// The device used to load this catalog. Use it for subsequent detail and media requests.
    public let device: DiscoveredDevice
    /// Device model, when reported.
    public let model: String?
    /// Entries returned by the index. Some may still need detailed metadata.
    public let episodes: [RecordingEntry]
    /// A nonfatal issue reported while reading the catalog.
    public let warning: String?

    /// Groups a device and its catalog entries into a single snapshot.
    public init(device: DiscoveredDevice, model: String?, episodes: [RecordingEntry], warning: String?) {
        self.device = device
        self.model = model
        self.episodes = episodes
        self.warning = warning
    }
}

/// Owns temporary ZIP archives. Retain the export until all readers, including share sheets,
/// finish. Releasing the last reference removes the staging directory.
public final class RecordingExport: Identifiable, Sendable {
    /// A unique identifier for this export operation.
    public let id = UUID()
    /// One temporary archive per requested episode, in request order. Copy these files to keep them
    /// beyond the export’s lifetime.
    public let urls: [URL]
    private let directory: URL

    fileprivate init(staged paths: [URL], episodes: [RecordingEntry]) throws {
        guard !paths.isEmpty, paths.count == episodes.count else {
            throw WendyError(message: "The device returned an incomplete export.")
        }
        let manager = FileManager.default
        directory = manager.temporaryDirectory.appendingPathComponent("wendy-exports-\(id)", isDirectory: true)
        try manager.createDirectory(at: directory, withIntermediateDirectories: false)
        var files: [URL] = []
        do {
            for (index, pair) in zip(paths, episodes).enumerated() {
                let title = Self.fileTitle(pair.1.title)
                let filename = String(format: "%03d", index + 1) + "-\(title).zip"
                let url = directory.appendingPathComponent(filename)
                try manager.moveItem(at: pair.0, to: url)
                files.append(url)
            }
        } catch {
            try? manager.removeItem(at: directory)
            throw error
        }
        urls = files
    }

    private static func fileTitle(_ value: String) -> String {
        var safe = ""
        let letters = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "-_ "))
        for scalar in value.unicodeScalars {
            let piece = letters.contains(scalar) ? String(scalar) : "-"
            if safe.utf8.count + piece.utf8.count > 100 { break }
            safe += piece
        }
        return safe.isEmpty ? "Recording" : safe
    }

    deinit { try? FileManager.default.removeItem(at: directory) }
}

extension HostSession {
    private static let recordingQueue = DispatchQueue(label: "dev.wendy.recording-library",
                                                        qos: .userInitiated, attributes: .concurrent)

    // One automatic media read at a time, independent of catalog and playback.
    private static let thumbnailQueue = DispatchQueue(label: "dev.wendy.recording-thumbnails", qos: .utility)

    private func readRecordings<T: Sendable>(
        device: DiscoveredDevice, queue: DispatchQueue = HostSession.recordingQueue, _ operation: @escaping @Sendable (UInt64, UnsafeMutablePointer<CChar>, Int32) throws -> T
    ) async throws -> T {
        guard !device.lite else { throw WendyError(message: "Wendy Lite does not store recordings.") }
        try Task.checkCancellation()
        let request = WDBeginRecordingRead()
        guard request != 0 else { throw WendyError(message: "Recording access is paused. Refresh to try again.") }
        defer { WDEndRecordingRead(request) }
        return try await withTaskCancellationHandler {
            try await BlockingWork.run(on: queue) {
                try Self.withCString(device.selector) { selector in
                    try operation(request, selector, device.requiresMTLS ? 1 : 0)
                }
            }
        } onCancel: {
            WDEndRecordingRead(request)
        }
    }

    /// Loads a catalog without replacing the primary connection. Wendy Lite does not support
    /// recording storage. Cancelling this task interrupts the device read.
    public func recordingLibrary(device: DiscoveredDevice) async throws -> RecordingLibrary {
        try await readRecordings(device: device) { request, selector, secure in
            guard let p = WDRecordingLibrary(request, selector, secure) else {
                throw WendyError(message: "Missing recording library.")
            }
            defer { WDRecordingLibraryFree(p) }
            try Self.check(p.pointee.status)
            let episodes = try NativeBuffer.checked(start: p.pointee.items, count: p.pointee.count)
                .map { try Self.recordingEpisode($0) }
            let warning = Self.string(p.pointee.warning)
            let model = Self.string(p.pointee.model)
            return RecordingLibrary(device: device, model: model.isEmpty ? nil : model,
                                          episodes: episodes, warning: warning.isEmpty ? nil : warning)
        }
    }

    /// Loads up to ``RecordingEntry/detailBatchLimit`` entries from the same device. The result
    /// preserves order and retains the original entry if its details are unavailable.
    public func recordingDetails(device: DiscoveredDevice, episodes: [RecordingEntry]) async throws -> [RecordingEntry] {
        guard !episodes.isEmpty else { return [] }
        guard episodes.count <= RecordingEntry.detailBatchLimit else {
            throw WendyError(message: "Too many recordings in one request.")
        }
        return try await readRecordings(device: device) { request, selector, secure in
            let strings = NativeStrings()
            defer { withExtendedLifetime(strings) {} }
            var ids: [UnsafeMutablePointer<CChar>?] = try episodes.map { try strings.add($0.id) }
            return try ids.withUnsafeMutableBufferPointer { buffer in
                guard let p = WDRecordingDetails(request, selector, secure, buffer.baseAddress, buffer.count) else {
                    throw WendyError(message: "Missing recording details.")
                }
                defer { WDRecordingLibraryFree(p) }
                try Self.check(p.pointee.status)
                guard p.pointee.count == episodes.count else {
                    throw WendyError(message: "The device returned an incomplete batch of recording details.")
                }
                let rows = try NativeBuffer.checked(start: p.pointee.items, count: p.pointee.count)
                return try zip(episodes, rows).map { existing, row in
                    guard Self.string(row.id) == existing.id else {
                        throw WendyError(message: "The device returned details for another recording.")
                    }
                    return row.details_loaded == 0 ? existing : try Self.recordingEpisode(row, index: existing)
                }
            }
        }
    }

    private static func recordingEpisode(_ row: WDRecordingEpisode, index: RecordingEntry? = nil) throws -> RecordingEntry {
        let id = string(row.id)
        guard !id.isEmpty, row.size_bytes >= 0, row.duration_seconds.isFinite else {
            throw WendyError(message: "Invalid recording entry.")
        }
        let title = string(row.title)
        let synced: Bool? = switch string(row.upload_state) {
        case "uploaded": true
        case "local", "pending", "uploading", "failed": false
        default: nil
        }
        return RecordingEntry(id: id, title: index?.title ?? (title.isEmpty ? id : title),
            started: index?.started ?? (row.started_ns == 0 ? nil : Date(timeIntervalSince1970: Double(row.started_ns) / 1e9)),
            bytes: index?.bytes ?? row.size_bytes, duration: row.duration_seconds < 0 ? nil : row.duration_seconds,
            trigger: row.trigger.map { String(cString: $0) },
            kind: RecordingKind(agentKind: string(row.kind)), synced: synced,
            topics: string(row.topics).split(separator: "\n").map(String.init), detailsLoaded: row.details_loaded != 0,
            campaign: row.campaign.map { String(cString: $0) }, previewFile: row.preview_file.map { String(cString: $0) },
            previewCounts: try Array(NativeBuffer.checked(start: row.preview_counts, count: row.preview_count)))
    }

    /// Fetches the format identifier and encoded thumbnail bytes for an episode. Pass the matching
    /// entry’s ``RecordingEntry/previewFile`` as `file`.
    public func recordingThumbnail(device: DiscoveredDevice, episode: String, file: String) async throws -> (String, Data) {
        try await readRecordings(device: device, queue: Self.thumbnailQueue) { request, selector, secure in
            try Self.withCString(episode) { id in
                try Self.withCString(file) { descriptor in
                    guard let p = WDRecordingThumbnail(request, selector, secure, id, descriptor) else {
                        throw WendyError(message: "Missing thumbnail.")
                    }
                    defer { WDRecordingThumbnailFree(p) }
                    try Self.check(p.pointee.status)
                    guard let bytes = p.pointee.bytes, p.pointee.count > 0 else { throw WendyError(message: "Empty thumbnail.") }
                    return (Self.string(p.pointee.format), Data(bytes: bytes, count: p.pointee.count))
                }
            }
        }
    }

    private static let recordingSummaryQueue = DispatchQueue(label: "dev.wendy.recording-summary", qos: .userInitiated)
    private static let recordingAudioQueue = DispatchQueue(label: "dev.wendy.recording-audio", qos: .userInitiated)

    /// Loads an episode from the specified device with its discovery transport policy. Task
    /// cancellation interrupts this read. Retain the snapshot throughout playback.
    public func visualEpisode(device: DiscoveredDevice, episode: String, mode: RecordingLoadMode = .full) async throws -> RecordingSnapshot {
        let queue = mode == .summary ? Self.recordingSummaryQueue : mode == .audio ? Self.recordingAudioQueue : Self.recordingQueue
        return try await readRecordings(device: device, queue: queue) { request, selector, secure in
            try Self.withCString(episode) {
                try Self.decodeVisualSnapshot(WDRecordingData(request, selector, secure, $0, mode.rawValue))
            }
        }
    }

    /// Exports a nonempty selection as temporary ZIP files. Cancelling the task interrupts the
    /// transfer. Retain the returned owner while sharing or copying its files.
    public func exportRecordingEpisodes(device: DiscoveredDevice, episodes: [RecordingEntry]) async throws -> RecordingExport {
        try await readRecordings(device: device) { request, selector, secure in
            let strings = NativeStrings()
            defer { withExtendedLifetime(strings) {} }
            var ids: [UnsafeMutablePointer<CChar>?] = try episodes.map { try strings.add($0.id) }
            return try ids.withUnsafeMutableBufferPointer { buffer in
                guard let p = WDRecordingExport(request, selector, secure, buffer.baseAddress, buffer.count) else {
                    throw WendyError(message: "Missing recording export.")
                }
                defer { WDRecordingExportsFree(p) }
                try Self.check(p.pointee.status)
                let paths = try NativeBuffer.checked(start: p.pointee.paths, count: p.pointee.count)
                    .map { try NativeBuffer.file($0) }
                return try RecordingExport(staged: paths, episodes: episodes)
            }
        }
    }
}

/// Controls how much episode data the viewer fetches.
public enum RecordingLoadMode: Int32, Sendable {
    /// Loads the available playback tracks, including video and ROS data, within viewer limits.
    case full = 0
    /// Loads telemetry for a lightweight summary.
    case summary = 1
    /// Adds sensor and audio data while skipping video and ROS bags.
    case audio = 2
}
