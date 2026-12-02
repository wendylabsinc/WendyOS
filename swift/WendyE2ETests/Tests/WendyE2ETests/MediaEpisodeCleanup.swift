#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    extension MediaEpisodeFixture {
        func stop(_ cli: WendyE2ESession, id: String, name: String) async throws {
            let list = try await data(cli, ["episodes"])
            let active = try list["in_progress"].rows.only("active recording")
            try mediaRequire(
                active["name"] == .string(name) && active["id"] == .string(id)
                    && active["state"] == .string("recording")
                    && active["sources"] == .array([.string(Self.source)]),
                "Refusing to stop another recording"
            )
            let sealed = try await data(cli, ["stop"])
            try mediaRequire(
                sealed["name"] == .string(name) && sealed["id"] == .string(id)
                    && sealed["state"] == .string("complete"),
                "Wrong stop receipt"
            )
        }

        func after(_ cli: WendyE2ESession) async throws {
            // The body may have been cancelled after it acquired the recording. Keep the
            // recorder's task-local context, but give teardown its own cancellation state.
            let cleanup = Task { try await self.restoreOwnedResources(cli) }
            do { try await cleanup.value } catch {
                Issue.record("Owned camera cleanup failed: \(error)")
                throw error
            }
        }

        private func restoreOwnedResources(_ cli: WendyE2ESession) async throws {
            guard FileManager.default.fileExists(atPath: marker.path) else { return }
            let owner = try await owner(cli)
            do {
                try await restoreInventory(cli)
                if inference {
                    try mediaRequire(workers(owner: owner).isEmpty, "Detector survived teardown")
                }
            } catch {
                do { try await idle() } catch {
                    Issue.record("Camera cleanup also failed: \(error)")
                }
                throw error
            }
            try await idle()
            let result: MediaJSON =
                inference
                ? owner : .object(["episodes": .array([]), "holders": .array([]), "owner": owner])
            try result.store(work.appendingPathComponent("cleanup.json"))
            if !inference { try event(["completedPhase": "after"]) }
        }

        private func restoreInventory(_ cli: WendyE2ESession) async throws {
            let fm = FileManager.default
            let names = inference ? [name, name + "-peer"] : [name + "-first", name + "-second"]
            let owned = Set(
                names.filter {
                    fm.fileExists(
                        atPath: work.appendingPathComponent(
                            inference ? $0 + ".yaml" : $0 + "/intent.json"
                        ).path
                    )
                }
            )
            func check(_ row: MediaJSON) throws {
                let name = try row["name"].text
                let id = try row["id"].text
                try mediaRequire(owned.contains(name), "Foreign episode at cleanup")
                try TelemetryEpisodeFixture.requireSafeID(id)
                let start = work.appendingPathComponent(name + "/start.json")
                if !inference && fm.fileExists(atPath: start.path) {
                    try mediaRequire(
                        MediaJSON.read(start)["id"] == row["id"],
                        "Episode identity differs from start"
                    )
                }
            }
            var inventory = try await data(cli, ["episodes"])
            let active = try inventory["in_progress"].rows
            let initial = try inventory["episodes"].rows + active
            try initial.forEach(check)
            if inference {
                let campaigns = try await data(cli, ["campaign", "list"])["campaigns"].optionalRows
                try mediaRequire(
                    campaigns.allSatisfy { try owned.contains($0["name"].text) },
                    "Foreign campaign at cleanup"
                )
                for c in campaigns {
                    try await removeCampaign(
                        cli,
                        name: c["name"].text,
                        revision: c["revision"],
                        force: active.contains { $0["name"] == c["name"] }
                    )
                }
            } else {
                try mediaRequire(
                    active.count <= 1
                        && Set(try initial.map { try $0["name"].text }).count == initial.count,
                    "Ambiguous episode inventory"
                )
                if let row = active.first {
                    if row["state"] == .string("recording") {
                        try await stop(cli, id: row["id"].text, name: row["name"].text)
                    }
                    let deadline = ContinuousClock.now + .seconds(25)
                    while true {
                        let pending = try await data(cli, ["episodes"])["in_progress"].rows
                        if pending.isEmpty { break }
                        let closing = try pending.only("sealing episode")
                        try mediaRequire(
                            closing["id"] == row["id"] && closing["name"] == row["name"]
                                && [.string("sealing"), .string("draining")].contains(
                                    closing["state"]
                                ) && ContinuousClock.now < deadline,
                            "Unexpected pending recording"
                        )
                        try await Task.sleep(for: .milliseconds(250))
                    }
                }
            }
            if inference || !active.isEmpty { inventory = try await data(cli, ["episodes"]) }
            try mediaRequire(
                inventory["in_progress"] == .array([]),
                "Active recording survived cleanup"
            )
            let rows = try inventory["episodes"].rows
            try rows.forEach(check)
            for row in rows {
                let result = try await data(cli, ["delete", "--force", row["id"].text])
                try mediaRequire(
                    result["deleted"] == .bool(true) && result["episode"]["id"] == row["id"]
                        && result["episode"]["name"] == row["name"],
                    "Wrong deletion receipt"
                )
            }
            let final = try await data(cli, ["episodes"])
            try mediaRequire(
                final["episodes"] == .array([]) && final["in_progress"] == .array([]),
                "Private episode store did not return to baseline"
            )
            if inference {
                let final = try await data(cli, ["campaign", "list"])
                try mediaRequire(
                    final["campaigns"].optionalRows.isEmpty,
                    "Private campaigns survived teardown"
                )
            }
        }
    }
#endif
