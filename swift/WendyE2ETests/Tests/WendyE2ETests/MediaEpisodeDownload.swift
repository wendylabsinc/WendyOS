#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    extension MediaEpisodeFixture {
        struct StreamReceipt {
            let count: Int
            let first, last, origin, sealed: Int64
            let digest: String
        }

        /// The Agent may split or coalesce H.264 access units. Validate each index row against the
        /// on-disk segment first, then decode the entire ordered stream with an independent decoder.
        func decode(
            _ cli: WendyE2ESession,
            directory: URL,
            manifest: MediaJSON,
            camera: MediaJSON,
            earliest: Int64,
            frame: (Data) throws -> Void
        ) async throws -> StreamReceipt {
            let source = camera["source"]
            try mediaRequire(
                source["id"] == .string(Self.source) && source["kind"] == .string("camera")
                    && source["healthy"] == .bool(true)
                    && source["clock_domain"] == .string("GSTREAMER_PIPE/AGENT_RECEIPT")
                    && manifest["canonical_clock"] == .string("CLOCK_BOOTTIME"),
                "Camera metadata or capture clock differs"
            )
            let root = directory.appendingPathComponent("complete")
            let origin = try manifest["request_boottime_nanos"].int
            let stop = try manifest["capture_stopped_episode_nanos"].int
            let sealed = try manifest["stopped_episode_nanos"].int
            try mediaRequire(
                origin > 0 && stop > 0 && stop <= sealed && origin <= Int64.max - sealed,
                "Invalid capture interval"
            )
            var files: [String] = []
            for f in try manifest["files"].rows {
                let path = try f["path"].text
                if path.hasPrefix("cameras/") {
                    try mediaRequire(
                        f["source_id"] == .string(Self.source),
                        "Misattributed camera file \(path)"
                    )
                    files.append(path)
                }
            }
            let indexes = files.filter { $0.wholeMatch(of: /cameras\/[^\/]+\/index\.jsonl/) != nil }
            try mediaRequire(indexes.count == 1, "Expected one camera index")
            let folder = (indexes[0] as NSString).deletingLastPathComponent
            try mediaRequire(
                files.allSatisfy { ($0 as NSString).deletingLastPathComponent == folder },
                "Unexpected second camera folder"
            )
            let segments = Set(
                files.filter {
                    ($0 as NSString).lastPathComponent.wholeMatch(of: /segment-[0-9]{6}\.h264/)
                        != nil
                }
            )
            let rows = try MediaJSON.lines(root.appendingPathComponent(indexes[0]))
            try mediaRequire(
                !segments.isEmpty && rows.count >= 2 && Int64(rows.count) == camera["count"].int,
                "Wrong segment or camera sample count"
            )
            let first = try rows[0]["canonical_episode_nanos"].int
            var previous = first
            var sample: Int64 = 0
            var current = ""
            var opened = Set<String>()
            var offset = 0
            var payload = Data()
            let stream = directory.appendingPathComponent("indexed.h264")
            let decoded = directory.appendingPathComponent("decoded.i420")
            try Data().write(to: stream, options: .withoutOverwriting)
            defer {
                do { try FileManager.default.removeItem(at: stream) } catch {
                    Issue.record("Encoded scratch cleanup: \(error)")
                }
            }
            let writer = try FileHandle(forWritingTo: stream)
            defer { try? writer.close() }
            for row in rows {
                let t = try row["canonical_episode_nanos"].int
                let id = try row["sample_id"].int
                let sum = t.addingReportingOverflow(origin)
                try mediaRequire(
                    earliest <= previous && previous <= t && t <= stop && !sum.overflow
                        && sum.partialValue == row["agent_receipt_boottime_nanos"].int
                        && row["canonical_uncertainty_nanos"].int >= 0,
                    "Invalid canonical receipt for sample \(id)"
                )
                try mediaRequire(
                    row["native_clock_domain"] == .string("CLOCK_REALTIME_AGENT_CAPTURE")
                        && row["native_timestamp_nanos"] == row["agent_capture_realtime_nanos"]
                        && row["native_timestamp_nanos"].int > 0
                        && row["mapping_segment"] == .string("receipt-bracket-v1") && id > sample
                        && row["codec"] == .string("VIDEO_CODEC_H264"),
                    "Invalid H.264 sample or clock mapping"
                )
                let segment = try row["segment"].text
                if current != segment {
                    try mediaRequire(
                        segments.contains(segment) && opened.insert(segment).inserted
                            && offset == payload.count,
                        "Unknown, repeated or partially indexed segment"
                    )
                    current = segment
                    payload = try Data(contentsOf: root.appendingPathComponent(segment))
                    offset = 0
                }
                let size = try row["byte_size"].int
                try mediaRequire(
                    row["byte_offset"].int == Int64(offset) && size > 0
                        && size <= Int64(payload.count - offset),
                    "Invalid byte range for sample \(id)"
                )
                let end = offset + Int(size)
                try writer.write(contentsOf: payload[offset..<end])
                offset = end
                sample = id
                previous = t
            }
            try mediaRequire(
                opened == segments && offset == payload.count && first < previous,
                "Incomplete stream or stationary capture clock"
            )
            try writer.close()
            let digest = try await hash(cli, stream)
            try Data().write(to: decoded, options: .withoutOverwriting)
            defer {
                do { try FileManager.default.removeItem(at: decoded) } catch {
                    Issue.record("Decoded scratch cleanup: \(error)")
                }
            }
            try await run(
                cli,
                "/usr/bin/gst-launch-1.0",
                [
                    "-q", "filesrc", "location=" + stream.path, "!", "typefind", "!", "h264parse",
                    "!",
                    "video/x-h264,stream-format=byte-stream,alignment=au", "!", "openh264dec", "!",
                    "video/x-raw,format=I420,width=320,height=240", "!", "filesink",
                    "location=" + decoded.path, "sync=false",
                ],
                seconds: 20
            )
            let input = try FileHandle(forReadingFrom: decoded)
            defer { try? input.close() }
            while let picture = try input.read(upToCount: 115200), !picture.isEmpty {
                try mediaRequire(picture.count == 115200, "Partial decoded I420 picture")
                try frame(picture)
            }
            return StreamReceipt(
                count: rows.count,
                first: first,
                last: previous,
                origin: origin,
                sealed: sealed,
                digest: digest
            )
        }

        static func matchesBars(_ frame: Data, phase: Int, toggle: Int) -> Bool {
            frame.withUnsafeBytes { bytes in
                let pixels = bytes.bindMemory(to: UInt8.self)
                for (bar, target) in V4L2Frame.lumas(phase, toggle).enumerated() {
                    let x = bar * 80 + 16
                    var sum = 0
                    for y in 16..<224 {
                        let start = 320 * y + x
                        for i in start..<(start + 48) {
                            let value = Int(pixels[i])
                            if abs(value - target) > 20 { return false }
                            sum += value
                        }
                    }
                    if abs(sum - target * 48 * 208) > 8 * 48 * 208 { return false }
                }
                return true
            }
        }

        func verifyBars(
            _ cli: WendyE2ESession,
            owner: MediaJSON,
            manifest: MediaJSON,
            directory: URL,
            phase: Int
        ) async throws -> MediaJSON {
            let camera = try manifest["sources"].rows.only("camera source")
            let label = try owner["label"].text
            try mediaRequire(
                manifest["boot_id"] == owner["boot"]
                    && camera["source"]["detail"].text.split(whereSeparator: \.isWhitespace)
                        .contains(Substring(label)),
                "Wrong camera label or boot"
            )
            var counts = [0, 0]
            let receipt = try await decode(
                cli,
                directory: directory,
                manifest: manifest,
                camera: camera,
                earliest: 0
            ) { picture in
                guard
                    let toggle = (0...1).first(where: {
                        Self.matchesBars(picture, phase: phase, toggle: $0)
                    })
                else {
                    throw MediaEvidenceError("Unexpected decoded phase \(phase) image")
                }
                counts[toggle] += 1
            }
            try mediaRequire(
                counts.allSatisfy { $0 > 0 },
                "Did not decode both observed phase \(phase) patterns"
            )
            return .object([
                "episode": manifest["id"], "source": .string(Self.source), "label": owner["label"],
                "boot": owner["boot"],
                "indexRows": .integer(Int64(receipt.count)),
                "firstReceiptOffset": .integer(receipt.first),
                "lastReceiptOffset": .integer(receipt.last), "origin": .integer(receipt.origin),
                "sealed": .integer(receipt.sealed),
                "encodedSHA256": .string(receipt.digest), "phase": .integer(Int64(phase)),
                "decodedPatterns": .array(counts.map { .integer(Int64($0)) }),
            ])
        }
    }

#endif
