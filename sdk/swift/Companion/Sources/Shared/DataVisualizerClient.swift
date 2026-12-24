import Foundation
import WendyHost

typealias DataVisualEpisodeFileMedia = WendyHost.RecordingEpisode.Media
typealias DataVisualEpisode = WendyHost.RecordingEpisode
typealias CampaignClip = WendyHost.CampaignClip
typealias CampaignClipsSnapshot = WendyHost.CampaignClipsSnapshot
typealias DataVisualTrack = WendyHost.RecordingTrack
typealias DataVisualSample = WendyHost.RecordingSample
typealias DataVisualSnapshot = WendyHost.RecordingSnapshot
typealias DataVisualAudio = WendyHost.RecordingAudio
typealias DataVisualVideo = WendyHost.RecordingVideo
typealias DataVisualMediaFiles = WendyHost.RecordingFiles

extension RecordingEpisode {
    /// A display name, falling back to the episode ID for unnamed recordings.
    public var title: String { name.isEmpty ? id : name }
}

extension CampaignClip {
    var durationLabel: String {
        guard duration >= 0 else { return "—" }
        return Duration.seconds(duration).formatted(.time(pattern: .minuteSecond))
    }
}

extension DataVisualTrack {
    var symbol: String {
        switch kind { case "camera", "image": return "camera"; case "audio": return "waveform"; case "lidar": return "cube.transparent"; case "ros2": return "point.3.connected.trianglepath.dotted"; case "numeric", "telemetry": return "waveform.path"; default: return "text.bubble" }
    }
}
