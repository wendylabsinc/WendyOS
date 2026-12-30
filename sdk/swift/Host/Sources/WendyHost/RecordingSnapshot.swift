@_spiOnly import CWendyHost
import Foundation

/// A recording produced by a campaign, including the trigger reason reported by the agent.
public struct CampaignClip: Identifiable, Sendable {
    /// Episode ID, campaign name, recording state and trigger reason.
    public let id, campaign, state, reason: String
    /// Start of the recorded clip.
    public let started: Date
    /// Reported size in bytes.
    public let bytes: Int64
    /// Clip duration in seconds. A negative value means unavailable.
    public let duration: Double

    /// Creates a campaign clip with a duration in seconds.
    public init(id: String, campaign: String, state: String, reason: String, started: Date, bytes: Int64, duration: Double) {
        self.id = id
        self.campaign = campaign
        self.state = state
        self.reason = reason
        self.started = started
        self.bytes = bytes
        self.duration = duration
    }
}

/// A campaign clip list with a separate warning for partial results.
public struct CampaignClipsSnapshot: Sendable {
    /// Campaign recordings returned by the device.
    public let clips: [CampaignClip]
    /// An empty string if the device reported no warning.
    public let warning: String

    /// Preserves a warning alongside the clips that could be loaded.
    public init(clips: [CampaignClip], warning: String) {
        self.clips = clips
        self.warning = warning
    }
}

/// A channel in an episode. Match its ID with the track key on samples and media.
public struct RecordingTrack: Identifiable, Sendable {
    /// Track identifier, display name, source kind and additional description.
    public let id, name, kind, detail: String

    /// Describes one channel within a playback snapshot.
    public init(id: String, name: String, kind: String, detail: String) {
        self.id = id
        self.name = name
        self.kind = kind
        self.detail = detail
    }
}

/// A timestamped observation from a recording track. The available payload depends on the track
/// kind.
public struct RecordingSample: Identifiable, Sendable {
    /// Index of this sample within its snapshot.
    public let id: Int
    /// Track ID, display label, details and measurement unit.
    public let track, label, detail, unit: String
    /// Timestamp in nanoseconds on the recording’s clock. It can be negative.
    public let timestamp: Int64
    /// Numeric measurement for this sample, when available.
    public let value: Double?
    /// Image payload, when available.
    public let image: Data?
    /// Three-dimensional coordinates for point-cloud samples.
    public var points: [SIMD3<Float>]
    /// The sample timestamp in seconds on the snapshot’s timeline.
    public var seconds: Double { Double(timestamp) / 1_000_000_000 }

    /// Creates a sample using a timestamp in nanoseconds.
    public init(id: Int, track: String, label: String, detail: String, unit: String, timestamp: Int64, value: Double?, image: Data?, points: [SIMD3<Float>] = []) {
        self.id = id
        self.track = track
        self.label = label
        self.detail = detail
        self.unit = unit
        self.timestamp = timestamp
        self.value = value
        self.image = image
        self.points = points
    }
}

/// A playable local audio segment. Keep the parent snapshot’s media owner alive while reading its
/// file.
public struct RecordingAudio: Identifiable, Sendable {
    /// Identifier of the corresponding audio track.
    public let track: String
    /// Temporary WAV file for the decoded audio segment.
    public let url: URL
    /// Segment bounds in seconds on the recording’s clock.
    public let start, end: Double
    /// The local segment URL, unique for this download.
    public var id: URL { url }

    /// Describes an existing audio file and its placement on the recording timeline.
    public init(track: String, url: URL, start: Double, end: Double) {
        self.track = track
        self.url = url
        self.start = start
        self.end = end
    }
}

/// A downloaded video and its frame timestamps. Keep the snapshot’s media owner alive during
/// playback.
public struct RecordingVideo: Identifiable, Sendable {
    /// Identifier of the corresponding video track.
    public let track: String
    /// Temporary movie file owned by the snapshot.
    public let url: URL
    /// Frame times in seconds on the recording’s clock.
    public let timestamps: [Double]
    /// The video track’s identifier.
    public var id: String { track }

    /// Returns the last frame time at or before the cursor, in seconds. Returns nil before the
    /// first frame.
    public func frame(at cursor: Double) -> Double? { timestamps.last { $0 <= cursor } }

    /// Describes an existing movie and its ordered frame times in seconds.
    public init(track: String, url: URL, timestamps: [Double]) {
        self.track = track
        self.url = url
        self.timestamps = timestamps
    }
}

/// A playback timeline with samples and temporary media. Retain this snapshot or its ``mediaFiles``
/// owner until readers finish. For the complete source data, export the episode.
public struct RecordingSnapshot: Sendable {
    /// The recording clock, device boot identifier and viewer warnings such as truncated samples.
    public let clock, bootID, warnings: String
    /// Timeline bounds in seconds on the recording’s clock. The start can differ from zero.
    public let start, end: Double
    /// Channels described by this snapshot.
    public let tracks: [RecordingTrack]
    /// Time-ordered observations for the loaded channels.
    public let samples: [RecordingSample]
    /// Downloaded movies and their timeline positions.
    public let videos: [RecordingVideo]
    /// Keeps the local video and audio files available to readers.
    public let mediaFiles: RecordingFiles
    /// Downloaded audio segments for playback.
    public var audio: [RecordingAudio]
    /// Timeline span in seconds, with a one-millisecond minimum for display calculations.
    public var duration: Double { max(end - start, 0.001) }

    /// Returns the last sample for a track at or before a cursor in seconds on the recording’s
    /// clock.
    public func latest(track: String, at cursor: Double) -> RecordingSample? {
        samples.last { $0.track == track && $0.seconds <= cursor }
    }

    /// Builds a playback timeline from ordered samples, media references and their file owner.
    public init(clock: String, bootID: String, warnings: String, start: Double, end: Double, tracks: [RecordingTrack], samples: [RecordingSample], videos: [RecordingVideo], mediaFiles: RecordingFiles, audio: [RecordingAudio] = []) {
        self.clock = clock
        self.bootID = bootID
        self.warnings = warnings
        self.start = start
        self.end = end
        self.tracks = tracks
        self.samples = samples
        self.videos = videos
        self.mediaFiles = mediaFiles
        self.audio = audio
    }
}

/// An operation on the device’s manual recording, independent of campaign clips.
public enum RecordingAction: Sendable {
    /// Returns the current manual recording if one is active.
    case status
    /// Starts recording the requested source identifiers.
    case start
    /// Stops the active manual recording.
    case stop

    var native: WDVisualRecordingAction {
        switch self {
        case .status: WD_RECORDING_STATUS
        case .start: WD_RECORDING_START
        case .stop: WD_RECORDING_STOP
        }
    }
}
