@_spiOnly import CWendyHost
import Foundation

extension HostSession {
    /// Queries or changes the primary device’s manual recording. Starting requires 1 to 256 source
    /// identifiers. Status returns nil when no manual recording is active. Check status before
    /// retrying an interrupted command.
    public func visualRecording(session: UInt64, action: RecordingAction, name: String = "", sources: Set<String> = []) async throws -> RecordingEpisode? {
        try await perform {
            let strings = NativeStrings()
            defer { withExtendedLifetime(strings) {} }
            var ids: [UnsafeMutablePointer<CChar>?] = try sources.sorted().map { try strings.add($0) }
            return try ids.withUnsafeMutableBufferPointer { buffer in
                guard let p = WDVisualRecording(session, action.native, try strings.add(name), buffer.baseAddress, buffer.count) else { throw WendyError(message: "Missing recording result.") }
                defer { WDVisualEpisodesFree(p) }
                try Self.check(p.pointee.status)
                guard let row = try NativeBuffer.checked(start: p.pointee.items, count: p.pointee.count).first else { return nil }
                return RecordingEpisode(id: Self.string(row.id), name: Self.string(row.name), state: Self.string(row.state), started: Date(timeIntervalSince1970: Double(row.started_ns) / 1e9), bytes: row.size_bytes)
            }
        }
    }

    /// Lists campaign recordings for the primary connection. Check the returned warning for
    /// incomplete results.
    public func campaignClips(session: UInt64) async throws -> CampaignClipsSnapshot {
        try await Self.visualPerform {
            guard let p = WDCampaignClips(session) else { throw WendyError(message: "Missing campaign recordings.") }
            defer { WDCampaignClipsFree(p) }
            try Self.check(p.pointee.status)
            let clips = try NativeBuffer.checked(start: p.pointee.items, count: p.pointee.count).map {
                CampaignClip(id: Self.string($0.id), campaign: Self.string($0.campaign), state: Self.string($0.state), reason: Self.string($0.reason),
                             started: Date(timeIntervalSince1970: Double($0.started_ns) / 1e9), bytes: $0.size_bytes, duration: $0.duration_seconds)
            }
            return CampaignClipsSnapshot(clips: clips, warning: Self.string(p.pointee.warning))
        }
    }

    /// Lists episodes on the primary connection, newest first.
    public func visualEpisodes(session: UInt64) async throws -> [RecordingEpisode] {
        try await Self.visualPerform {
            guard let p = WDVisualEpisodes(session) else { throw WendyError(message: "Missing episode list.") }
            defer { WDVisualEpisodesFree(p) }
            try Self.check(p.pointee.status)
            return try NativeBuffer.checked(start: p.pointee.items, count: p.pointee.count).map {
                RecordingEpisode(id: Self.string($0.id), name: Self.string($0.name), state: Self.string($0.state),
                                  started: Date(timeIntervalSince1970: Double($0.started_ns) / 1_000_000_000), bytes: $0.size_bytes)
            }.sorted { $0.started == $1.started ? $0.id < $1.id : $0.started > $1.started }
        }
    }

    /// Downloads one ZIP archive to a caller-owned destination. A successful export replaces an
    /// existing file at that URL. Cancelling a running request may still leave the completed
    /// archive in place.
    public func exportVisualEpisode(session: UInt64, episode: String, destination: URL) async throws {
        try await Self.visualPerform {
            try Self.withCString(episode) { id in
                guard let p = WDVisualEpisodeExport(session, id) else { throw WendyError(message: "Missing episode export.") }
                defer { WDVisualExportFree(p) }
                try Self.check(p.pointee.status)
                let source = try NativeBuffer.file(p.pointee.local_path)
                // Stage beside the destination for an atomic replacement on its volume.
                let staged = destination.deletingLastPathComponent().appendingPathComponent(".wendy-export-\(UUID().uuidString).zip")
                defer { try? FileManager.default.removeItem(at: staged) }
                try FileManager.default.copyItem(at: source, to: staged)
                if FileManager.default.fileExists(atPath: destination.path) {
                    _ = try FileManager.default.replaceItemAt(destination, withItemAt: staged)
                } else { try FileManager.default.moveItem(at: staged, to: destination) }
            }
        }
    }

    /// Loads a full playback snapshot on the active connection. Keep the snapshot alive until
    /// playback ends.
    public func visualEpisode(session: UInt64, episode: String) async throws -> RecordingSnapshot {
        try await Self.visualPerform {
            try Self.withCString(episode) { try Self.decodeVisualSnapshot(WDVisualEpisodeLoad(session, $0)) }
        }
    }

    static func decodeVisualSnapshot(_ p: UnsafeMutablePointer<WDVisualSnapshotResult>?) throws -> RecordingSnapshot {
        guard let p else { throw WendyError(message: "Missing episode data.") }
        defer { WDVisualSnapshotFree(p) }
        try Self.check(p.pointee.status)
        let tracks = try NativeBuffer.checked(start: p.pointee.tracks, count: p.pointee.track_count).map {
            RecordingTrack(id: Self.string($0.id), name: Self.string($0.name), kind: Self.string($0.kind), detail: Self.string($0.detail))
        }
        let samples = try NativeBuffer.checked(start: p.pointee.samples, count: p.pointee.sample_count).enumerated().map { index, s in
            RecordingSample(id: index, track: Self.string(s.track), label: Self.string(s.label), detail: Self.string(s.detail), unit: Self.string(s.unit),
                             timestamp: s.timestamp_ns, value: s.has_value == 0 ? nil : s.value,
                             image: s.image_count == 0 ? nil : try Data(NativeBuffer.checked(start: s.image, count: s.image_count)),
                             points: try NativeBuffer.checked(start: s.points, count: s.point_count).map { SIMD3<Float>($0.x, $0.y, $0.z) })
        }
        let media = RecordingFiles()
        let videos = try NativeBuffer.checked(start: p.pointee.videos, count: p.pointee.video_count).map { video in
            let path = try NativeBuffer.file(video.local_path)
            return RecordingVideo(track: Self.string(video.track), url: try media.adopt(path),
                                   timestamps: try NativeBuffer.checked(start: video.timestamps, count: video.timestamp_count).map { Double($0) / 1_000_000_000 })
        }
        let audio = try NativeBuffer.checked(start: p.pointee.audio, count: p.pointee.audio_count).map { a in
            RecordingAudio(track: Self.string(a.track), url: try media.adopt(NativeBuffer.file(a.local_path), extension: "wav"), start: Double(a.start_ns) / 1e9, end: Double(a.end_ns) / 1e9)
        }
        return RecordingSnapshot(clock: Self.string(p.pointee.clock), bootID: Self.string(p.pointee.boot_id), warnings: Self.string(p.pointee.warnings),
                                  start: Double(p.pointee.start_ns) / 1_000_000_000, end: Double(p.pointee.end_ns) / 1_000_000_000,
                                  tracks: tracks, samples: samples, videos: videos, mediaFiles: media, audio: audio)
    }
}

// Episode downloads can be large. Keep them off the shared command queue so
// device selection, app actions, and other panes remain responsive.
private enum RecordingWorker {
    static let queue = DispatchQueue(label: "sh.wendy.data-visualizer", qos: .userInitiated)
}

private extension HostSession {
    static func visualPerform<T: Sendable>(queue: DispatchQueue = RecordingWorker.queue, _ work: @escaping @Sendable () throws -> T) async throws -> T {
        try await BlockingWork.run(on: queue) {
            try work()
        }
    }
}

extension HostSession {
    /// Reads in-progress clips for one campaign. Set `trigger` to true to request a new manual
    /// trigger and return the resulting clip.
    public func homeCampaign(session: UInt64, name: String, trigger: Bool = false) async throws -> [RecordingEpisode] {
        try await perform {
            try Self.withCString(name) { name in
                guard let p = WDHomeCampaign(session, name, trigger ? 1 : 0) else { throw WendyError(message: "Missing campaign status.") }
                defer { WDVisualEpisodesFree(p) }
                try Self.check(p.pointee.status)
                return try NativeBuffer.checked(start: p.pointee.items, count: p.pointee.count).map { row in
                    RecordingEpisode(id: Self.string(row.id), name: Self.string(row.name), state: Self.string(row.state),
                                      started: Date(timeIntervalSince1970: Double(row.started_ns) / 1e9), bytes: row.size_bytes)
                }
            }
        }
    }
}
