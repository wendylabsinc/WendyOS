import Foundation

/// Independent of the Agent's encoder. Header layout matches read_export.py;
/// message fields follow wendy/agent/apps/v1/recording.proto in the shared pin.
enum ApplicationRecordingVerifier {
    private static let maximumLength = (1 << 20) + (64 << 10)

    private static func require(_ condition: @autoclosure () throws -> Bool, _ why: String) throws {
        guard try condition() else { throw RecordingVerificationError(why) }
    }

    static func crc32c(_ body: Data) -> UInt32 {
        var crc = UInt32.max
        for byte in body {
            crc ^= UInt32(byte)
            for _ in 0..<8 { crc = (crc >> 1) ^ (crc & 1 == 0 ? 0 : 0x82f6_3b78) }
        }
        return ~crc
    }

    private static func read(_ count: Int, from handle: FileHandle) throws -> Data {
        var data = Data()
        while data.count < count {
            guard let next = try handle.read(upToCount: count - data.count), !next.isEmpty else {
                throw RecordingVerificationError("Truncated WDR frame")
            }
            data.append(next)
        }
        return data
    }

    private static func withFrames(_ url: URL, check: (FileHandle) throws -> Void) throws {
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        try check(handle)
        try require(
            (try handle.read(upToCount: 1))?.isEmpty != false,
            "Unexpected trailing WDR bytes"
        )
    }

    private struct Receipt: Decodable {
        let app, id: String
        let envelope: Data
    }

    private static func frame(
        _ handle: FileHandle,
        work: URL,
        app: String,
        phase: String
    ) throws -> RecordingWire {
        let receipt = try JSONDecoder().decode(
            Receipt.self,
            from: Data(contentsOf: work.appendingPathComponent(phase + ".json"))
        )
        let id = app + "-" + phase
        let sent = try RecordingWire(receipt.envelope)
        try require(
            receipt.app == app && receipt.id == id && sent.string(1) == id,
            "Sender identity mismatch"
        )
        let header = try read(8, from: handle)
        let length = header.prefix(4).reduce(0) { ($0 << 8) | Int($1) }
        let crc = header.suffix(4).reduce(UInt32(0)) { ($0 << 8) | UInt32($1) }
        try require((1...maximumLength).contains(length), "Invalid WDR frame length")
        let body = try read(length, from: handle)
        try require(crc32c(body) == crc, "WDR CRC32C mismatch")
        let stored = try RecordingWire(body)
        let record = try stored.message(1)
        try require(
            stored.string(2) == app && stored.string(3).isEmpty && stored.string(4) == "samples"
                && record.matchesRecord(sent),
            "Export identity or record differs from sender envelope"
        )
        let descriptor = try stored.message(5)
        // The descriptor's optional timestamp field, event and model are strings
        // even when a particular campaign does not select them.
        for field: UInt32 in [5, 6, 7] { _ = try descriptor.string(field) }
        let channel = try descriptor.message(3)
        try require(
            descriptor.string(1) == "application/protobuf"
                && descriptor.string(2) == "wendy.agent.apps.v1.TimeSeriesBatch"
                && descriptor.string(4) == "CLOCK_BOOTTIME"
                && channel.string(1) == "temperature" && channel.string(2) == "float64"
                && channel.string(3) == "Cel",
            "Wrong stream descriptor or channel"
        )
        let batch = try RecordingWire(record.bytes(2))
        let timing = try batch.message(1)
        let start = try timing.integer(5)
        let boot = try timing.string(2)
        // The last sample is 2 ms after the first. Subtract only after ordering
        // both timestamps to avoid overflow on corrupt signed protobuf input.
        let arrival = try stored.integer(6)
        try require(
            timing == sent.message(7) && timing.string(1) == "CLOCK_BOOTTIME"
                && timing.integer(3) == 3
                && start > 0 && start == sent.integer(3) && timing.integer(6) == 1_000_000
                && (timing.fields[4] ?? []).allSatisfy { $0 == .bytes(Data()) }
                && !boot.isEmpty && boot == sent.string(4) && stored.string(7) == boot
                && arrival >= start && arrival - start >= 2_000_000 && stored.integer(8) > 0,
            "Sample or receipt clock mismatch"
        )
        let column = try batch.message(2)
        try require(
            Set(column.fields.keys).isDisjoint(with: [1, 3, 4, 5])
                && column.message(2).doubles(1) == [21.5, 21.6, 21.4],
            "Wrong temperature samples"
        )
        return stored
    }

    static func verifyExport(work: URL, file: String, app: String, phase: String) throws {
        try withFrames(work.appendingPathComponent(file)) { handle in
            _ = try frame(handle, work: work, app: app, phase: phase)
        }
    }

    private struct Manifest: Decodable {
        struct ModelIO: Decodable { let binary_outcome_log: String }
        struct Source: Decodable {
            struct Identity: Decodable { let id: String }
            let source: Identity
            let count, actual_offset_nanos, requested_offset_nanos: Int64?
        }
        let boot_id, canonical_clock: String
        let request_boottime_nanos, capture_stopped_episode_nanos, stopped_episode_nanos: Int64
        let model_io: ModelIO
        let sources: [Source]
    }

    static func verifyEpisode(work: URL, app: String, bufferSeconds: Int64) throws {
        let (window, overflow) = bufferSeconds.multipliedReportingOverflow(by: 1_000_000_000)
        try require(!overflow && window > 0, "Invalid campaign buffer")
        let dir = work.appendingPathComponent("complete")
        let manifest = try JSONDecoder().decode(
            Manifest.self,
            from: Data(contentsOf: dir.appendingPathComponent("manifest.json"))
        )
        let origin = manifest.request_boottime_nanos
        let stop = manifest.capture_stopped_episode_nanos
        let sealed = manifest.stopped_episode_nanos
        try require(
            manifest.model_io.binary_outcome_log == "records.wdr"
                && manifest.canonical_clock == "CLOCK_BOOTTIME"
                && !manifest.boot_id.isEmpty && origin > 0 && stop > 0 && sealed > stop,
            "Invalid episode log or clock boundaries"
        )
        try withFrames(dir.appendingPathComponent("records.wdr")) { handle in
            for phase in ["first", "newest"] {
                let stored = try frame(handle, work: work, app: app, phase: phase)
                let arrival = try stored.integer(6) - origin
                let offset = try stored.integer(9)
                try require(
                    stored.integer(10) == 1 && stored.string(7) == manifest.boot_id
                        && offset == stored.message(1).integer(3) - origin,
                    "Record outside episode boot clock"
                )
                if phase == "first" {
                    let sources = manifest.sources.filter { $0.source.id == "applications" }
                    try require(
                        stored.integer(11) == 1 && offset < 0 && arrival < 0 && sources.count == 1
                            && sources[0].count == 2 && sources[0].actual_offset_nanos == offset
                            && sources[0].requested_offset_nanos == -window && offset >= -window,
                        "Wrong application count, pre-trigger sample or offset"
                    )
                } else {
                    try require(
                        stored.integer(11) == 0 && offset > stop && arrival < sealed,
                        "Newest record outside post-capture drain"
                    )
                }
            }
        }
    }
}
