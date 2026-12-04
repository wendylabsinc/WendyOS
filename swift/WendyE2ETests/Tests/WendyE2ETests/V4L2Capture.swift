#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    struct V4L2Capture {
        let fixture: MediaEpisodeFixture
        let cli: WendyE2ESession
        let owner: MediaJSON

        static func binding(_ cli: WendyE2ESession, agent: WendyE2ESession) throws -> MediaJSON {
            #if !arch(arm64)
                throw MediaEvidenceError("V4L2 capture requires the ARM64 camera guest")
            #else
                try mediaRequire(
                    cli.machine.isLocal && agent.machine.isLocal && cli.machine.os == .linux
                        && agent.machine.os == .linux
                        && WendyE2EEnvironment.isolation == .perTest
                        && !WendyE2EEnvironment.parallel
                        && MediaEpisodeFixture.text("/proc/sys/kernel/hostname")
                            == "lima-e2e-coverage-runtime"
                        && MediaEpisodeFixture.text("/proc/sys/kernel/osrelease")
                            == "6.8.0-151-generic",
                    "Wrong camera guest or isolation"
                )
                let env = ProcessInfo.processInfo.environment
                let path = try #require(env["WENDY_E2E_V4L2_OWNER"])
                let journal = URL(fileURLWithPath: path)
                try mediaRequire(
                    journal.resolvingSymlinksInPath().path == path
                        && journal.lastPathComponent == "camera-owner.json",
                    "Invalid camera journal path"
                )
                let address = try #require(WendyE2EEnvironment.deviceAddress)
                let match = try #require(address.wholeMatch(of: /127\.0\.0\.1:([0-9]{1,5})/))
                let port = try #require(UInt16(match.1))
                try mediaRequire(
                    ["WENDY_AGENT_SOCKET", "WENDY_E2E_CLI_ADDRESS", "WENDY_E2E_AGENT_ADDRESS"]
                        .allSatisfy { (env[$0] ?? "").isEmpty },
                    "Unexpected target override"
                )
                let run = try #require(WendyE2EEnvironment.runDirectory)
                let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
                let pid = try #require(
                    Int32(try MediaEpisodeFixture.text(run + "/managed-agent/pid"))
                )
                try mediaRequire(
                    pid > 1
                        && MediaEpisodeFixture.sameFile("/proc/\(pid)/exe", bin + "/wendy-agent"),
                    "Unexpected managed Agent"
                )
                try MediaEpisodeFixture.requireAgentListeners(pid, primaryPort: port)
                return try MediaEpisodeFixture.cameraOwner(journal: journal, agent: pid)
            #endif
        }

        func capture() async throws {
            let feeder = MediaEpisodeFixture.repo.appendingPathComponent(
                "swift/WendyE2ETests/Support/v4l2/v4l2-feed.py"
            )
            let label = try owner["label"].text
            guard mkdir(fixture.work.path, 0o700) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            defer {
                do { try FileManager.default.removeItem(at: fixture.work) } catch {
                    Issue.record("Could not remove capture workspace: \(error)")
                }
            }
            var report: MediaJSON?
            try await fixture.withPhaseFeeder(cli, owner: owner, script: feeder) { writer in
                var abi: [String: MediaJSON] = [:]
                for mode in ["inspect", "native-probe"] {
                    let result = try await fixture.run(
                        cli,
                        "/usr/bin/python3",
                        ["-BI", feeder.path, mode, label]
                    )
                    abi[mode] = try MediaJSON.parse(Data(result.utf8))
                }
                let binary = try #require(WendyE2EEnvironment.cliBinDirectory) + "/wendy"
                let address = try #require(WendyE2EEnvironment.deviceAddress)
                let target = ["--device", address]
                let list = try await cli.run(
                    executable: binary,
                    arguments: target + ["device", "camera", "list", "--json"],
                    timeoutSeconds: 12,
                    requireUTF8: true
                )
                try list.requireSuccess()
                let inventory = try JSONDecoder().decode(
                    MediaJSON.self,
                    from: Data(list.stdout.utf8)
                )
                let camera = try inventory.rows.only("public camera")
                try mediaRequire(
                    camera["id"] == .integer(63) && camera["name"] == .string(label)
                        && camera["path"] == .string("/dev/video63")
                        && camera["online"] == .bool(true),
                    "Unexpected camera listing"
                )
                let args =
                    target + [
                        "--json", "device", "camera", "view", "--id", "63", "--width", "320",
                        "--height", "240", "--stdout", "--non-interactive",
                    ]
                let fifo = fixture.work.appendingPathComponent("encoded.fifo").path
                guard mkfifo(fifo, 0o600) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                let decoderArgs =
                    ["gst-launch-1.0", "-q"]
                    + "fdsrc fd=0 ! typefind ! h264parse ! video/x-h264,stream-format=byte-stream,alignment=au ! openh264dec ! video/x-raw,format=I420 ! fdsink fd=1 sync=false"
                    .split(separator: " ").map(String.init)
                let result = try await cli.withProcess(
                    executable: "/bin/sh",
                    arguments: [
                        "-c", #"fifo=$1; shift; exec "$@" > "$fifo""#, "encode", fifo, binary,
                    ] + args,
                    capture: .streaming,
                    timeoutSeconds: 140
                ) { encoded in
                    try await encoded.closeStdin()
                    return try await cli.withProcess(
                        executable: "/bin/sh",
                        arguments: [
                            "-c", #"fifo=$1; shift; exec "$@" < "$fifo""#, "decode", fifo,
                            "/usr/bin/" + decoderArgs[0],
                        ] + decoderArgs.dropFirst(),
                        capture: .streaming,
                        timeoutSeconds: 140
                    ) { decoder in
                        try await readStreams(
                            binary: binary,
                            args: args,
                            writer: writer,
                            encoded: encoded,
                            decoder: decoder
                        )
                    }
                }
                var pids = result.pids
                pids["list"] = .integer(Int64(try #require(Int32(list.processID ?? ""))))
                report = MediaJSON.object([
                    "agent": owner["agent"], "cliPIDs": .object(pids),
                    "producer": .array([
                        .string(String(result.producer.pid)),
                        .string(String(result.producer.birth)),
                    ]), "inventory": inventory, "inputABI": .object(abi),
                    "phases": .object(result.phases),
                ])
            }
            let fields = try #require(report)
            let dir = try #require(cli.recorder?.testDirectoryPath)
            let file = URL(fileURLWithPath: dir).appendingPathComponent("v4l2-capture.json")
            // Keep the label first for existing line-oriented recording consumers.
            let encoder = JSONEncoder()
            let labelJSON = try encoder.encode(label)
            let payload = try encoder.encode(fields)
            let bytes = Data(#"{"label":"#.utf8) + labelJSON + Data(",".utf8) + payload.dropFirst()
            try bytes.write(to: file, options: .withoutOverwriting)
            try await cli.sh("cat " + LocalCLIAssertions.quote(file.path))
        }

        private struct CaptureResult: Sendable {
            var pids: [String: MediaJSON]
            var phases: [String: MediaJSON]
            let producer: MediaEpisodeFixture.ProcessIdentity
        }

        private func readStreams(
            binary: String,
            args: [String],
            writer: MediaEpisodeFixture.PhaseFeeder,
            encoded: WendyE2ELiveProcess,
            decoder: WendyE2ELiveProcess
        ) async throws -> CaptureResult {
            let decoded = V4L2FrameReader(
                stream: decoder,
                format: .i420,
                fixture: fixture,
                cli: cli
            )
            let first = try await decoded.observe(phase: 0)
            let producer = try fixture.producer(owner: owner)
            var result = CaptureResult(
                pids: ["encoded": .integer(Int64(await encoded.pid))],
                phases: ["0": .object(["decoded": first])],
                producer: producer
            )
            for phase in [1, 3] {
                let (pid, rawFrames, decodedFrames) = try await cli.withProcess(
                    executable: binary,
                    arguments: args + ["--raw"],
                    capture: .streaming,
                    timeoutSeconds: 35
                ) { raw in
                    try await raw.closeStdin()
                    let reader = V4L2FrameReader(
                        stream: raw,
                        format: .yuyv,
                        fixture: fixture,
                        cli: cli
                    )
                    try writer.advance(phase)
                    async let rawFrames = reader.observe(phase: phase)
                    async let decodedFrames = decoded.observe(phase: phase)
                    let samples = try await (rawFrames, decodedFrames)
                    try mediaRequire(
                        fixture.producer(owner: owner) == producer,
                        "Native producer restarted while sharing"
                    )
                    let deadline = ContinuousClock.now + .seconds(4)
                    try await raw.signal(SIGINT, deadline: deadline)
                    try await reader.drain(phase: phase, deadline: deadline)
                    let diagnostic = try await Self.cancelled(raw, deadline: deadline)
                    try mediaRequire(
                        diagnostic.components(separatedBy: "raw frames:").count == 2
                            && diagnostic.contains(
                                "raw frames: 320x240 YUYV, 640 bytes per line, 153600 bytes per frame"
                            ),
                        "Unexpected raw layout"
                    )
                    return (await raw.pid, samples.0, samples.1)
                }
                result.pids["raw\(phase)"] = .integer(Int64(pid))
                result.phases[String(phase)] = .object(["raw": rawFrames, "decoded": decodedFrames])
                if phase == 1 {
                    try writer.advance(2)
                    result.phases["2"] = .object(["decoded": try await decoded.observe(phase: 2)])
                    try mediaRequire(
                        fixture.producer(owner: owner) == producer,
                        "Capture restarted after raw cancellation"
                    )
                }
            }
            try mediaRequire(
                MediaEpisodeFixture.identity(writer.identity.pid) == writer.identity,
                "Feeder exited before final cancellation"
            )
            let deadline = ContinuousClock.now + .seconds(6)
            try await encoded.signal(SIGINT, deadline: deadline)
            try await decoded.drain(phase: 3, deadline: deadline)
            _ = try await Self.cancelled(encoded, deadline: deadline)
            try await decoder.wait(deadline: deadline).requireCleanForegroundExit()
            return result
        }

        private static func cancelled(
            _ process: WendyE2ELiveProcess,
            deadline: ContinuousClock.Instant
        ) async throws -> String {
            let exit = try await process.wait(deadline: deadline)
            let bytes = try await process.stderrSnapshot()
            try mediaRequire(bytes.count <= 16384, "Oversized viewer diagnostics")
            let text = try #require(String(bytes: bytes, encoding: .utf8))
            let errors = try text.split(separator: "\n").filter { $0.hasPrefix(#"{"error":"#) }.map
            {
                try MediaJSON.parse(Data($0.utf8))["error"]["code"].text
            }
            try mediaRequire(
                !exit.timedOut && exit.signal == 0
                    && ((exit.code == 0 && errors.isEmpty)
                        || (exit.code == 1 && errors == ["context_canceled"])),
                "Unexpected viewer cancellation \(exit), \(errors)"
            )
            return text
        }
    }
#endif
