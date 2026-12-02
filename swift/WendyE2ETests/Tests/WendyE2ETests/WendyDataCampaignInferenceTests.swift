import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data campaign inference'` {
    /**
     A camera alternates between two annotated photographs. The CPU campaign
     records the person once per appearance, stops its worker while a second
     campaign records, and resumes detection with a new worker. Its episodes
     remain downloadable after removal, with matching pictures and boxes.
     */
    @Test(
        .enabled(
            if: WendyE2EMachine.current.os == .linux
                && ProcessInfo.processInfo.environment["WENDY_E2E_INFERENCE_CAMPAIGN"] == "1",
            "Requires the reserved camera, frozen CPU runtime and private Linux Agent"
        )
    )
    func `records detections and preserves peer capture across disarm and rearm`()
        async throws
    {
        #if os(Linux)
            let fixture = try MediaEpisodeFixture(inference: true)
            let scenario = CLIAndAgentScenario(
                before: { try await fixture.before($0, agent: $1) },
                after: { cli, _ in try await fixture.after(cli) }
            )
            try await scenario.run(authenticated: false) { cli, _ in
                let owner = try await fixture.owner(cli)
                let photos = try await EpisodePhotos(cli: cli, fixture: fixture, owner: owner)
                try await photos.withFeed {
                    try await fixture.camera(cli, owner: owner, destination: fixture.work)
                    let name = fixture.name
                    let peer = name + "-peer"
                    let peerRevision = try await fixture.deploy(cli, name: peer, peer: true)
                    let revision = try await fixture.deploy(cli, name: name, peer: false)
                    var worker = try await fixture.ready(cli, revision: revision, owner: owner)
                    var producer = try await fixture.producer(cli, owner: owner)
                    var episodes: [MediaEpisodeFixture.TriggeredEpisode] = []
                    for appearance in 1...3 {
                        let negative = try await photos.show("negative")
                        // Fill the eight-second pre-roll with actual negative pictures and CPU predictions.
                        try await Task.sleep(for: .seconds(11))
                        let positive = try await photos.show("positive")
                        let id = try await fixture.awaitEpisode(
                            cli,
                            campaign: name,
                            existing: Set(episodes.map(\.id))
                        )
                        episodes.append(
                            .init(
                                id: id,
                                name: name,
                                revision: revision,
                                positive: positive,
                                negative: negative,
                                peer: false
                            )
                        )
                        try mediaRequire(
                            fixture.workers(owner: owner) == [worker],
                            "Detector restarted during capture"
                        )
                        try fixture.memory(worker, producer: producer)
                        guard appearance == 2 else { continue }

                        let disarm = try await fixture.data(cli, ["campaign", "disarm", name])
                        let disarmed = try await fixture.inspectCampaign(
                            cli,
                            name: name,
                            revision: revision,
                            state: "disarmed"
                        )
                        try #require(
                            disarm["changed"] == .bool(true)
                                && disarmed["inference_status"]["state"] == .string("disarmed")
                        )
                        try fixture.requireWorkerExited(worker, owner: owner)
                        let surviving = try await fixture.producer(cli, owner: owner)
                        try #require(surviving == producer)
                        try fixture.event([
                            "disarmedWorker": worker.receipt,
                            "survivingProducer": surviving.receipt.map(String.init),
                        ])
                        _ = try await fixture.inspectCampaign(
                            cli,
                            name: peer,
                            revision: peerRevision,
                            state: "armed"
                        )
                        try await Task.sleep(for: .seconds(3))
                        let trigger = try await fixture.data(
                            cli,
                            ["campaign", "trigger", peer, "--reason", "peer-check"]
                        )
                        let peerProducer = try await fixture.producer(cli, owner: owner)
                        try #require(peerProducer == producer)
                        let peerID = try await fixture.awaitEpisode(
                            cli,
                            campaign: peer,
                            existing: Set(episodes.map(\.id))
                        )
                        try mediaRequire(
                            trigger["id"] == .string(peerID)
                                && fixture.workers(owner: owner).isEmpty,
                            "Wrong peer recording or detector survived"
                        )
                        episodes.append(
                            .init(
                                id: peerID,
                                name: peer,
                                revision: peerRevision,
                                positive: positive,
                                negative: negative,
                                peer: true
                            )
                        )

                        _ = try await photos.show("negative")
                        let arm = try await fixture.data(cli, ["campaign", "arm", name])
                        try #require(arm["changed"] == .bool(true))
                        let replacement = try await fixture.ready(
                            cli,
                            revision: revision,
                            owner: owner
                        )
                        try #require(replacement != worker)
                        worker = replacement
                        // Rearm establishes the producer for the next detector lifetime. Removing
                        // that detector must leave this producer serving the peer campaign.
                        producer = try await fixture.producer(cli, owner: owner)
                    }
                    try await fixture.removeCampaign(cli, name: name, revision: revision)
                    try fixture.requireWorkerExited(worker, owner: owner)
                    let remainingProducer = try await fixture.producer(cli, owner: owner)
                    try #require(remainingProducer == producer)
                    _ = try await fixture.inspectCampaign(
                        cli,
                        name: peer,
                        revision: peerRevision,
                        state: "armed"
                    )
                    let inventory = try await fixture.data(cli, ["episodes"])
                    let ids = try inventory["episodes"].rows.map { try $0["id"].text }
                    try #require(
                        inventory["in_progress"] == .array([])
                            && ids.sorted() == episodes.map(\.id).sorted()
                    )
                    try MediaJSON.array(episodes.map(\.receipt)).store(
                        fixture.work.appendingPathComponent("episodes.json")
                    )
                    var verified: [MediaJSON] = []
                    for episode in episodes {
                        let dest = fixture.work.appendingPathComponent(episode.id)
                        try FileManager.default.createDirectory(
                            at: dest,
                            withIntermediateDirectories: false
                        )
                        let manifest = try await fixture.download(
                            cli,
                            id: episode.id,
                            name: episode.name,
                            to: dest
                        )
                        let result = try await fixture.verifyDetection(
                            cli,
                            owner: owner,
                            episode: episode,
                            manifest: manifest,
                            directory: dest,
                            photos: photos.frames
                        )
                        verified.append(result)
                    }
                    try MediaJSON.array(verified).store(
                        fixture.work.appendingPathComponent("verified.json")
                    )
                    try await fixture.removeCampaign(cli, name: peer, revision: peerRevision)
                }
            }
        #else
            Issue.record("Camera inference requires Linux")
        #endif
    }
}
