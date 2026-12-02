#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    extension MediaEpisodeFixture {
        static let model = "facebook/detr-resnet-50"
        static let revision = "1d5f47bd3bdd2c4bbfa585418ffe6da5028b4c0b"
        static let detection = "person_detected"

        struct TriggeredEpisode {
            let id, name: String
            let revision: MediaJSON
            let positive, negative: Int64
            let peer: Bool
            var receipt: MediaJSON {
                .array([
                    .string(id), .string(name), revision, .integer(positive), .integer(negative),
                    .bool(peer),
                ])
            }
        }

        static func signature(_ frame: Data, packed: Bool) -> [Int] {
            frame.withUnsafeBytes { bytes in
                let p = bytes.bindMemory(to: UInt8.self)
                var sig: [Int] = []
                sig.reserveCapacity(3600)
                for y in stride(from: 4, to: 240, by: 8) {
                    for x in stride(from: 4, to: 320, by: 8) {
                        let i = y * 320 + x
                        let uv = y / 2 * 160 + x / 2
                        sig.append(Int(p[packed ? 2 * i : i]))
                        sig.append(Int(p[packed ? 2 * i + 1 : 76800 + uv]))
                        sig.append(Int(p[packed ? 2 * i + 3 : 96000 + uv]))
                    }
                }
                return sig
            }
        }

        /// COCO val2017 annotation 442619 on image 785 is in 640×425 coordinates.
        static func matchesPersonBox(_ box: [Double]) -> Bool {
            guard box.count == 4, box.allSatisfy(\.isFinite) else { return false }
            let x = box[0]
            let y = box[1]
            let r = box[2]
            let b = box[3]
            guard r > x && b > y else { return false }
            let ax = 280.79 / 2
            let ay = 44.73 * 240 / 425
            let ar = (280.79 + 218.70) / 2
            let ab = (44.73 + 346.68) * 240 / 425
            let intersection = max(0, min(r, ar) - max(x, ax)) * max(0, min(b, ab) - max(y, ay))
            return intersection / ((r - x) * (b - y) + (ar - ax) * (ab - ay) - intersection) >= 0.5
        }

        func verifyDetection(
            _ cli: WendyE2ESession,
            owner: MediaJSON,
            episode: TriggeredEpisode,
            manifest: MediaJSON,
            directory: URL,
            photos: [String: Data]
        ) async throws -> MediaJSON {
            let expression = episode.peer ? "manual" : "event:" + Self.detection
            let trigger = manifest["trigger"]
            try mediaRequire(
                trigger["campaign_name"] == .string(episode.name)
                    && trigger["campaign_revision"] == episode.revision
                    && trigger["expression"] == .string(expression)
                    && trigger["reason"] == .string(episode.peer ? "peer-check" : expression)
                    && manifest["boot_id"] == owner["boot"],
                "Wrong trigger, revision or boot"
            )
            let sources = try manifest["sources"].rows
            let camera = try sources.filter { $0["source"]["id"] == .string(Self.source) }.only(
                "camera"
            )
            let applications = try sources.filter { $0["source"]["id"] == .string("applications") }
                .only("applications source")
            try mediaRequire(sources.count == 2, "Unexpected inference sources")
            let origin = try manifest["request_boottime_nanos"].int
            try mediaRequire(
                origin > 0 && episode.negative > 0 && episode.negative < episode.positive,
                "Invalid source transition stamps"
            )
            let earliest = (episode.peer ? episode.positive : episode.negative) - origin
            let refs = photos.mapValues { Self.signature($0, packed: true) }
            var groups: [(name: String, count: Int)] = []
            let stream = try await decode(
                cli,
                directory: directory,
                manifest: manifest,
                camera: camera,
                earliest: earliest
            ) { frame in
                let sig = Self.signature(frame, packed: false)
                let matches = refs.filter { _, ref in
                    zip(sig, ref).reduce(0) { $0 + abs($1.0 - $1.1) } < sig.count * 9
                }
                try mediaRequire(
                    matches.count == 1,
                    "Decoded image does not uniquely match a COCO reference"
                )
                let name = try #require(matches.keys.first)
                if groups.last?.name == name {
                    groups[groups.count - 1].count += 1
                } else {
                    groups.append((name, 1))
                }
            }
            try mediaRequire(
                groups.map(\.name) == (episode.peer ? ["positive"] : ["negative", "positive"])
                    && groups.allSatisfy { $0.count >= 2 },
                "Unexpected decoded sequence \(groups)"
            )
            let files = try manifest["files"].rows.filter { $0["path"] == .string("events.jsonl") }
            try mediaRequire(
                files.allSatisfy { $0["source_id"] == .string("applications") },
                "Foreign event attribution"
            )
            let records =
                files.isEmpty
                ? []
                : try MediaJSON.lines(directory.appendingPathComponent("complete/events.jsonl"))
            let count = applications["count"] == .null ? 0 : try applications["count"].int
            try mediaRequire(Int64(records.count) == count, "Wrong application record count")
            if episode.peer {
                try mediaRequire(records.isEmpty, "Disarmed peer recorded detector activity")
            } else {
                try mediaRequire(
                    episode.negative <= origin + stream.first
                        && origin + stream.first < episode.positive
                        && episode.positive <= origin + stream.last,
                    "Input switch outside recorded sample interval"
                )
                try Self.verifyPredictions(records, episode: episode, origin: origin)
            }
            return .object([
                "id": .string(episode.id), "samples": .integer(Int64(stream.count)),
                "records": .integer(Int64(count)),
                "sha256": .string(stream.digest),
                "groups": .array(
                    groups.map { .array([.string($0.name), .integer(Int64($0.count))]) }
                ),
            ])
        }

        static func detectionRows(_ attributes: MediaJSON) throws -> [MediaJSON] {
            guard case .object(let fields) = attributes, let detections = fields["detections"]
            else {
                throw MediaEvidenceError("Prediction is missing attributes.detections")
            }
            return try detections.optionalRows
        }

        static func verifyPredictions(
            _ records: [MediaJSON],
            episode: TriggeredEpisode,
            origin: Int64
        ) throws {
            var positives: [MediaJSON] = []
            var events: [MediaJSON] = []
            var negatives: [Int64] = []
            for record in records {
                let a = record["attributes"]
                try mediaRequire(
                    record["version"] == .integer(1)
                        && record["app_id"] == .string("sh.wendy.campaign." + episode.name)
                        && record["model"] == .string(model)
                        && a["campaign"] == .string(episode.name)
                        && a["model_version"] == .string(revision)
                        && a["source_id"] == .string(source),
                    "Foreign prediction"
                )
                try mediaRequire(
                    a["width"] == .integer(320) && a["height"] == .integer(240)
                        && a["accelerator"] == .string("cpu") && a["precision"] == .string("fp32")
                        && a["runtime_results_dropped"] == .integer(0)
                        && a["input_reference_status"]
                            == .string("encoded_stream_decode_does_not_preserve_sample_ids"),
                    "Wrong prediction provenance"
                )
                let stamp = try record["agent_receipt_boottime_nanos"].int
                let t = try origin.addingReportingOverflow(record["episode_nanos"].int)
                try mediaRequire(
                    !t.overflow && t.partialValue == stamp,
                    "Inconsistent record clock"
                )
                let detections = try detectionRows(a)
                if !detections.isEmpty {
                    let boxes = try detections.map { d in
                        let box = try d["box"].rows.map { try $0.double }
                        try mediaRequire(
                            stamp >= episode.positive && d["label"] == .string("person")
                                && (0.9...1).contains(try d["score"].double)
                                && box.count == 4 && box.allSatisfy(\.isFinite),
                            "Detection failed phase, score, label or coordinates"
                        )
                        return box
                    }
                    try mediaRequire(
                        boxes.contains(where: matchesPersonBox),
                        "Detection missed the COCO annotation"
                    )
                }
                switch record["type"] {
                case .string("event"):
                    try mediaRequire(
                        record["name"] == .string(detection) && !detections.isEmpty,
                        "Unexpected event"
                    )
                    events.append(record)
                case .string("prediction"):
                    if detections.isEmpty {
                        negatives.append(stamp)
                    } else {
                        positives.append(record)
                    }
                default: throw MediaEvidenceError("Unexpected application record type")
                }
            }
            let event = try events.only("person event")
            let triggered = try event["agent_receipt_boottime_nanos"].int
            try mediaRequire(
                positives.contains {
                    try $0["attributes"] == event["attributes"]
                        && $0["agent_receipt_boottime_nanos"].int <= triggered
                },
                "No matching prediction before the trigger"
            )
            let cleared = negatives.filter { episode.negative <= $0 && $0 < episode.positive }
            try mediaRequire(
                cleared.count >= 2 && cleared.max()! - cleared.min()! >= 2_000_000_000,
                "No sustained negative scoring"
            )
            try mediaRequire(
                negatives.allSatisfy { $0 < triggered },
                "Empty prediction after the person appeared"
            )
            try mediaRequire(
                positives.contains {
                    try $0["agent_receipt_boottime_nanos"].int - triggered > 4_000_000_000
                },
                "No positive prediction beyond cooldown"
            )
        }
    }
#endif
