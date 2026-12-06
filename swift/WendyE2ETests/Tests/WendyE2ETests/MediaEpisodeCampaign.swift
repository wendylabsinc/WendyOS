#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    extension MediaEpisodeFixture {
        func deploy(_ cli: WendyE2ESession, name: String, peer: Bool) async throws -> MediaJSON {
            let inference: [String: MediaJSON] = [
                "model": .string(Self.model), "revision": .string(Self.revision),
                "accelerator": .string("cpu"), "labels": .array([.string("person")]),
                "threshold": .number(0.9),
                "rate": .integer(2), "event": .string(Self.detection), "clear_after": .string("2s"),
                "cooldown": .string("4s"), "enabled": .bool(true),
            ]
            var cfg: [String: MediaJSON] = [
                "version": .integer(1), "name": .string(name),
                "sources": .array([
                    .object([
                        "camera": .string(Self.source),
                        "capture": .object(["mode": .string("continuous")]),
                    ])
                ]),
                "capture": .object([
                    "buffer": .string(peer ? "1s" : "8s"),
                    "after_trigger": .string(peer ? "5s" : "10s"), "drain": .string("0s"),
                    "triggers": .array([
                        .object(["event": .string(peer ? "peer_unused" : Self.detection)])
                    ]),
                ]),
                "upload": .object(["when": .string("manual")]),
                "export": .object(["annotation": .string("none")]),
            ]
            if !peer { cfg["inference"] = .object(inference) }
            let path = work.appendingPathComponent(name + ".yaml")
            // The CLI reads YAML. Its double-quoted scalars accept literal path separators.
            let encoder = JSONEncoder()
            encoder.outputFormatting = .withoutEscapingSlashes
            try encoder.encode(MediaJSON.object(cfg)).write(to: path, options: .withoutOverwriting)
            let r = try await data(
                cli,
                ["campaign", "deploy", path.path, "--skip-cloud-registration"]
            )
            try mediaRequire(
                r["name"] == .string(name) && r["state"] == .string("armed")
                    && !r["revision"].text.isEmpty,
                "Wrong deployed campaign or revision"
            )
            if !peer {
                try mediaRequire(
                    inference.allSatisfy { r["inference"][$0.key] == $0.value },
                    "Deployed detector configuration differs"
                )
            }
            return r["revision"]
        }

        func inspectCampaign(
            _ cli: WendyE2ESession,
            name: String,
            revision: MediaJSON,
            state: String
        ) async throws -> MediaJSON {
            let r = try await data(cli, ["campaign", "inspect", name])
            try mediaRequire(
                r["name"] == .string(name) && r["revision"] == revision
                    && r["state"] == .string(state),
                "Campaign identity or state changed"
            )
            return r
        }

        func ready(
            _ cli: WendyE2ESession,
            revision: MediaJSON,
            owner: MediaJSON
        ) async throws -> ProcessIdentity {
            let deadline = ContinuousClock.now + .seconds(60)
            repeat {
                let r = try await inspectCampaign(
                    cli,
                    name: name,
                    revision: revision,
                    state: "armed"
                )
                let status = r["inference_status"]
                try mediaRequire(
                    !["error", "failed"].contains(try status["state"].text)
                        && [.null, .string("")].contains(status["error"]),
                    "Detector error: \(status)"
                )
                if status["state"] == .string("running")
                    && status["sources"][Self.source] == .string("detecting")
                    && status["accelerator"]["active"] == .string("cpu")
                {
                    let found = try workers(owner: owner)
                    try mediaRequire(
                        found.count == 1,
                        "Expected exactly one managed detector worker"
                    )
                    try event([
                        "worker": found[0].receipt,
                        "status": try JSONSerialization.jsonObject(
                            with: JSONEncoder().encode(status)
                        ),
                    ])
                    return found[0]
                }
                try await Task.sleep(for: .milliseconds(500))
            } while ContinuousClock.now < deadline
            throw MediaEvidenceError("CPU detector never scored its camera")
        }

        func awaitEpisode(
            _ cli: WendyE2ESession,
            campaign: String,
            existing: Set<String>
        ) async throws -> String {
            let deadline = ContinuousClock.now + .seconds(32)
            repeat {
                let list = try await data(cli, ["episodes"])
                let active = try list["in_progress"].rows
                let rows = try list["episodes"].rows
                let ids = try Set(rows.map { try $0["id"].text })
                let new = ids.subtracting(existing)
                try mediaRequire(
                    ids.count == rows.count && existing.isSubset(of: ids)
                        && new.count + active.count <= 1
                        && active.allSatisfy { $0["name"] == .string(campaign) },
                    "Duplicate, missing or foreign recording"
                )
                if let id = new.first {
                    let row = try rows.filter { $0["id"] == .string(id) }.only(
                        "new complete episode"
                    )
                    try mediaRequire(
                        row["name"] == .string(campaign) && row["state"] == .string("complete"),
                        "Wrong sealed episode"
                    )
                    try TelemetryEpisodeFixture.requireSafeID(id)
                    return id
                }
                try await Task.sleep(for: .milliseconds(400))
            } while ContinuousClock.now < deadline
            throw MediaEvidenceError("No complete episode for \(campaign)")
        }
        func removeCampaign(
            _ cli: WendyE2ESession,
            name: String,
            revision: MediaJSON,
            force: Bool = false
        ) async throws {
            let r = try await data(cli, ["campaign", "remove", name] + (force ? ["--force"] : []))
            try mediaRequire(
                r["name"] == .string(name) && r["revision"] == revision,
                "Wrong campaign removal receipt"
            )
        }
    }
#endif
