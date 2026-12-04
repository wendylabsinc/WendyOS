#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    struct ALSACapture {
        let name: String
        let card: Int
        let pcm: URL

        init(_ cli: WendyE2ESession, agent: WendyE2ESession) throws {
            try mediaRequire(
                cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux
                    && agent.machine.os == .linux && WendyE2EEnvironment.isolation == .perTest
                    && !WendyE2EEnvironment.parallel,
                "Expected a serial, per-test managed local Agent"
            )
            let label = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_ALOOP_CARD"])
            try mediaRequire(
                label.wholeMatch(of: /WdyE2E[0-9a-f]{8}/) != nil,
                "Invalid loopback card name"
            )
            name = label
            let sound = URL(fileURLWithPath: "/sys/class/sound")
            let cards = try FileManager.default.contentsOfDirectory(atPath: sound.path).filter {
                $0.wholeMatch(of: /card[0-9]+/) != nil
            }
            try mediaRequire(cards.count == 1, "Expected exactly one allocated sound card")
            let node = sound.appendingPathComponent(cards[0])
            card = try #require(Int(cards[0].dropFirst(4)))
            pcm = URL(fileURLWithPath: "/proc/asound").appendingPathComponent(cards[0])
            try mediaRequire(
                MediaEpisodeFixture.text(node.appendingPathComponent("id").path) == name
                    && node.appendingPathComponent("device/driver/module").resolvingSymlinksInPath()
                        .path == "/sys/module/snd_aloop",
                "Sound card or driver differs from the reserved loopback"
            )
            for side in ["pcm0p", "pcm1c"] {
                let subs = try FileManager.default.contentsOfDirectory(
                    atPath: pcm.appendingPathComponent(side).path
                )
                try mediaRequire(
                    subs.filter { $0.hasPrefix("sub") } == ["sub0"],
                    "Expected one loopback substream"
                )
            }
        }

        private func text(_ path: String) throws -> String {
            try MediaEpisodeFixture.text(pcm.appendingPathComponent(path).path)
        }

        private func poll(seconds: Int, reason: String, _ condition: () throws -> Bool) async throws
        {
            let deadline = ContinuousClock.now + .seconds(seconds)
            while try !condition() {
                try Task.checkCancellation()
                try mediaRequire(.now < deadline, reason)
                try await Task.sleep(for: .milliseconds(25))
            }
        }

        func idle(seconds: Int) async throws {
            for side in ["pcm0p", "pcm1c"] {
                try await poll(seconds: seconds, reason: "\(side) still open") {
                    try text(side + "/sub0/status") == "closed"
                }
            }
        }

        private func owner(_ side: String) throws -> Int32? {
            let status = try text(side + "/sub0/status")
            let ids = status.split(separator: "\n").compactMap { line -> Int32? in
                let parts = line.split(separator: ":", maxSplits: 1)
                guard parts.count == 2, parts[0].trimmingCharacters(in: .whitespaces) == "owner_pid"
                else { return nil }
                return Int32(parts[1].trimmingCharacters(in: .whitespaces))
            }
            try mediaRequire(ids.count <= 1, "Multiple PCM owners")
            return ids.first
        }

        private func output(_ cli: WendyE2ESession, _ argv: [String]) async throws -> String {
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["LC_ALL=C"] + argv,
                timeoutSeconds: 12,
                requireUTF8: true
            )
            try result.requireSuccess()
            return result.stdout
        }

        private func inputID(_ cli: WendyE2ESession, _ command: [String]) async throws -> UInt32 {
            struct Row: Decodable {
                let id: UInt32
                let name, description: String
                let type: Int
            }
            let listing = try await output(cli, command + ["list"])
            let rows = try JSONDecoder().decode([Row].self, from: Data(listing.utf8))
            var ids = Set<UInt32>()
            var capture: UInt32?
            for (tool, direction) in [("aplay", 2), ("arecord", 1)] {
                let inventory = try await output(cli, ["/usr/bin/" + tool, "-l"])
                var devices: [String] = []
                for line in inventory.split(separator: "\n") {
                    guard line.hasPrefix("card \(card): \(name) ["),
                        let match = line.firstMatch(of: /\], device ([0-9]+):/)
                    else { continue }
                    let device = String(match.1)
                    devices.append(device)
                    let matches = rows.filter {
                        $0.type == direction && $0.name == "plughw:\(card),\(device)"
                    }
                    try mediaRequire(matches.count == 1, "Unexpected CLI audio endpoint")
                    let row = matches[0]
                    try mediaRequire(
                        row.id > 0 && ids.insert(row.id).inserted
                            && row.description.hasPrefix(name + " ["),
                        "Duplicate or foreign audio device ID"
                    )
                    if direction == 1 && device == "1" { capture = row.id }
                }
                try mediaRequire(devices.sorted() == ["0", "1"], "Incomplete \(tool) inventory")
            }
            try mediaRequire(rows.count == ids.count, "Unexpected CLI audio endpoints")
            return try #require(capture)
        }

        func capture(_ cli: WendyE2ESession) async throws {
            try await idle(seconds: 0)
            let agent = try MediaEpisodeFixture.managedMediaAgent()
            let bin = try #require(WendyE2EEnvironment.cliBinDirectory)
            let address = try #require(WendyE2EEnvironment.deviceAddress)
            let command = [bin + "/wendy", "--device", address, "--json", "device", "audio"]
            let input = try await inputID(cli, command)
            let dir = URL(fileURLWithPath: try #require(cli.recorder?.testDirectoryPath))
            var hashes = Set<String>()
            var periods = Set<String>()
            for (suffix, positive) in [("first", true), ("reopen", false)] {
                let period = ALSAPCM.period(positive: positive)
                let file = dir.appendingPathComponent(suffix + ".period.s16le")
                try period.write(to: file, options: .withoutOverwriting)
                let samples = try await listen(
                    cli,
                    command: command,
                    agent: agent,
                    input: input,
                    period: period
                )
                let count = try ALSAPCM.count(samples, period: period)
                let captured = dir.appendingPathComponent(suffix + ".pcm.s16le")
                try samples.write(to: captured, options: .withoutOverwriting)
                func hash(_ url: URL) async throws -> String {
                    let result = try await output(cli, ["/usr/bin/sha256sum", url.path])
                    let hash = try #require(result.split(separator: " ").first)
                    try mediaRequire(
                        hash.wholeMatch(of: /[0-9a-f]{64}/) != nil,
                        "Invalid audio hash"
                    )
                    return String(hash)
                }
                let digest = try await hash(captured)
                let source = try await hash(file)
                try mediaRequire(
                    hashes.insert(digest).inserted && periods.insert(source).inserted,
                    "Replayed capture or period"
                )
                struct Receipt: Encodable {
                    let input: UInt32
                    let samples: Int
                    let pcmSHA256, periodSHA256: String
                }
                let row = Receipt(
                    input: input,
                    samples: count,
                    pcmSHA256: digest,
                    periodSHA256: source
                )
                try (JSONEncoder().encode(row) + Data([10])).write(
                    to: dir.appendingPathComponent(suffix + ".pcm.json"),
                    options: .withoutOverwriting
                )
                try await idle(seconds: 0)
            }
            _ = try await output(
                cli,
                ["/usr/bin/cat"]
                    + ["first", "reopen"].map {
                        dir.appendingPathComponent($0 + ".pcm.json").path
                    }
            )
        }

        private func listen(
            _ cli: WendyE2ESession,
            command: [String],
            agent: Int32,
            input: UInt32,
            period: Data
        ) async throws -> Data {
            let source = URL(fileURLWithPath: try #require(cli.workingDirectory))
                .appendingPathComponent(UUID().uuidString + ".s16le")
            var playback = Data()
            for _ in 0..<(32000 * 25 / period.count) { playback.append(period) }
            try playback.write(to: source, options: .withoutOverwriting)
            defer {
                do { try FileManager.default.removeItem(at: source) } catch {
                    Issue.record("Playback cleanup: \(error)")
                }
            }
            let args = [
                "-c", #"src=$1; shift; exec "$@" < "$src""#, "audio-writer", source.path,
                "/usr/bin/env", "LC_ALL=C", "/usr/bin/aplay", "-q", "-D", "hw:\(card),0,0", "-t",
                "raw", "-f", "S16_LE", "-r", "16000", "-c", "1",
            ]
            return try await cli.withProcess(
                executable: "/bin/sh",
                arguments: args,
                timeoutSeconds: 30
            ) { writer in
                let pid = await writer.pid
                try await poll(seconds: 4, reason: "ALSA writer did not open") {
                    try owner("pcm0p") == pid
                }
                let birth = try MediaEpisodeFixture.identity(pid)
                return try await cli.withProcess(
                    executable: "/usr/bin/env",
                    arguments: ["LC_ALL=C"] + command + [
                        "listen", "--id", String(input), "--sample-rate", "16000", "--channels",
                        "1", "--stdout", "--non-interactive",
                    ],
                    capture: .streaming,
                    timeoutSeconds: 18
                ) { listener in
                    try await listener.closeStdin()
                    var data = Data()
                    let deadline = ContinuousClock.now + .seconds(12)
                    while data.count < 40960 {
                        let chunk = try #require(
                            try await listener.readStdout(deadline: deadline),
                            "Early PCM EOF"
                        )
                        data.append(contentsOf: chunk)
                    }
                    let recorder = try #require(try owner("pcm1c"))
                    try mediaRequire(
                        MediaEpisodeFixture.sameFile("/proc/\(recorder)/exe", "/usr/bin/arecord")
                            && MediaEpisodeFixture.parent(recorder) == agent,
                        "ALSA recorder is not the managed Agent's child"
                    )
                    let params = try text("pcm1c/sub0/hw_params").split(separator: "\n")
                    try mediaRequire(
                        params.contains("format: S16_LE") && params.contains("channels: 1")
                            && params.contains {
                                $0.split(whereSeparator: \.isWhitespace).prefix(2).elementsEqual([
                                    "rate:", "16000",
                                ])
                            },
                        "Unexpected audio format"
                    )
                    try mediaRequire(
                        MediaEpisodeFixture.identity(pid) == birth,
                        "Playback terminated before SIGINT"
                    )
                    let end = ContinuousClock.now + .seconds(4)
                    try await listener.signal(SIGINT, deadline: end)
                    while let tail = try await listener.readStdout(deadline: end) {
                        data.append(contentsOf: tail)
                    }
                    let exit = try await listener.wait(deadline: end)
                    let diagnostic = try #require(
                        String(bytes: try await listener.stderrSnapshot(), encoding: .utf8)
                    )
                    let lines = diagnostic.split(separator: "\n")
                    try mediaRequire(
                        lines.contains("Streaming audio (Ctrl+C to stop)...") && !exit.timedOut
                            && exit.signal == 0,
                        "Invalid listen exit or diagnostic"
                    )
                    if exit.code == 0 {
                        try mediaRequire(
                            !lines.contains { $0.hasPrefix(#"{"error":"#) },
                            "Successful listener emitted an error"
                        )
                    } else {
                        let line = try #require(lines.last)
                        try mediaRequire(
                            exit.code == 1
                                && MediaJSON.parse(Data(line.utf8))["error"]["code"].text
                                    == "context_canceled",
                            "Unexpected listen cancellation"
                        )
                    }
                    try await poll(
                        seconds: 3,
                        reason: "Cancellation left the recorder or device open"
                    ) {
                        try text("pcm1c/sub0/status") == "closed"
                            && !FileManager.default.fileExists(atPath: "/proc/\(recorder)")
                    }
                    try mediaRequire(
                        MediaEpisodeFixture.identity(pid) == birth,
                        "Playback ended before recorder release"
                    )
                    return data
                }
            }
        }
    }
#endif
