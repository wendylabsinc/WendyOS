#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CLocalChatPlatform
    import Foundation
    import Testing
    import WendyE2ETesting
    import Glibc

    struct MediaEpisodeFixture: Sendable {
        static let source = "v4l2:/dev/video63"
        static let packet = URL(fileURLWithPath: "/home/ai.guest/e2e-camera-qualify-20261130")
        static let detector = URL(fileURLWithPath: "/root/wendy-inference-qualification")
        static let repo = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let work: URL
        var name: String { work.lastPathComponent }
        let inference: Bool
        var marker: URL { work.appendingPathComponent(inference ? "owner.json" : "armed.json") }

        init(inference: Bool = false) throws {
            self.inference = inference
            let path = try #require(WendyE2EEnvironment.runDirectory)
            let run = URL(fileURLWithPath: path).standardizedFileURL
            try mediaRequire(
                run.path == run.resolvingSymlinksInPath().path,
                "Redirected run directory"
            )
            work = run.appendingPathComponent(
                (inference ? "e2e-infer-" : "e2e-camera-") + UUID().uuidString.lowercased()
            )
        }

        func event(_ fields: [String: Any]) throws {
            var row = fields
            row["monotonic"] = ProcessInfo.processInfo.systemUptime
            let bytes = try JSONSerialization.data(withJSONObject: row) + [10]
            let fd = open(
                work.appendingPathComponent("events.jsonl").path,
                O_WRONLY | O_APPEND | O_CREAT | O_NOFOLLOW | O_CLOEXEC,
                0o600
            )
            guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            try file.write(contentsOf: bytes)
            try file.close()
        }

        @discardableResult
        func run(
            _ cli: WendyE2ESession,
            _ executable: String,
            _ arguments: [String],
            seconds: Int = 12
        ) async throws -> String {
            let r = try await cli.run(
                executable: executable,
                arguments: arguments,
                timeoutSeconds: seconds
            )
            if arguments.contains(Self.detector.appendingPathComponent("stage_runtime.py").path) {
                try event([
                    "command": [executable] + arguments,
                    "status": r.status.exitCode as Any? ?? r.status.description,
                    "stderr": r.stderr, "stdout": r.stdout,
                ])
            }
            try r.requireSuccess()
            return r.stdout
        }

        func data(
            _ cli: WendyE2ESession,
            _ args: [String],
            in directory: URL? = nil,
            receipt: URL? = nil
        ) async throws -> MediaJSON {
            let bin = try #require(WendyE2EEnvironment.cliBinDirectory)
            let cmd = [bin + "/wendy", "--device", "127.0.0.1:50051", "--json", "data"] + args
            let seconds = args.first == "record" ? 25 : 12
            return try await machineJSON(
                cli,
                command: cmd,
                directory: directory,
                receipt: receipt,
                seconds: seconds
            )
        }

        /// The session's display text can replace invalid UTF-8. Tee the original stream into
        /// an exclusive, private file and parse those bytes. The recorder still sees stdout.
        static func captureOutput(
            _ cli: WendyE2ESession,
            command: [String],
            stdout: URL,
            directory: URL? = nil,
            seconds: Int
        ) async throws -> WendyE2EShellResult {
            let script = #"""
                umask 077
                [[ ! -e "$1" && ! -L "$1" ]] || exit 73
                set -C
                exec 3> "$1" || exit 73
                if [[ -n "$2" ]]; then cd -- "$2" || exit 72; fi
                shift 2
                "$@" | /usr/bin/tee /dev/fd/3
                codes=("${PIPESTATUS[@]}")
                (( codes[0] == 0 )) || exit "${codes[0]}"
                exit "${codes[1]}"
                """#
            return try await cli.run(
                executable: "/bin/bash",
                arguments: ["-c", script, "media-stdout", stdout.path, directory?.path ?? ""]
                    + command,
                timeoutSeconds: seconds
            )
        }

        func machineJSON(
            _ cli: WendyE2ESession,
            command: [String],
            directory: URL? = nil,
            receipt: URL? = nil,
            seconds: Int = 12
        ) async throws -> MediaJSON {
            let file =
                receipt
                ?? work.appendingPathComponent("stdout-" + UUID().uuidString.lowercased() + ".json")
            let r = try await Self.captureOutput(
                cli,
                command: command,
                stdout: file,
                directory: directory,
                seconds: seconds
            )
            try event([
                "command": command, "status": r.status.exitCode as Any? ?? r.status.description,
                "stdout": r.stdout, "stderr": r.stderr, "rawStdout": file.path,
            ])
            try r.requireSuccess()
            return try MediaJSON.read(file)
        }

        static func pin(_ cli: WendyE2ESession, _ file: URL, _ digest: String) async throws {
            let attributes = try FileManager.default.attributesOfItem(atPath: file.path)
            try mediaRequire(
                attributes[.type] as? FileAttributeType == .typeRegular,
                "Not a regular fixture: \(file.path)"
            )
            let r = try await cli.run(
                executable: "/usr/bin/sha256sum",
                arguments: [file.path],
                timeoutSeconds: 10
            )
            try r.requireSuccess()
            try mediaRequire(
                r.stdout == "\(digest)  \(file.path)\n",
                "Fixture digest mismatch: \(file.path)"
            )
        }

        func binding(_ cli: WendyE2ESession) async throws -> MediaJSON {
            #if arch(arm64)
                try mediaRequire(
                    Self.text("/proc/sys/kernel/hostname") == "lima-e2e-coverage-runtime"
                        && Self.text("/proc/sys/kernel/osrelease") == "6.8.0-151-generic",
                    "Wrong reserved camera guest or kernel"
                )
            #else
                throw MediaEvidenceError("Reserved virtual camera requires the arm64 guest")
            #endif
            let env = ProcessInfo.processInfo.environment
            try mediaRequire(
                cli.machine.isLocal && cli.machine.os == .linux
                    && WendyE2EEnvironment.isolation == .perTest
                    && !WendyE2EEnvironment.parallel
                    && WendyE2EEnvironment.deviceAddress == "127.0.0.1:50051"
                    && ["WENDY_AGENT_SOCKET", "WENDY_E2E_CLI_ADDRESS", "WENDY_E2E_AGENT_ADDRESS"]
                        .allSatisfy { (env[$0] ?? "").isEmpty },
                "Expected the serial local managed Linux Agent"
            )
            let root = work.deletingLastPathComponent()
            let managed = root.appendingPathComponent("managed-agent")
            let pid = try Int32(
                #require(Int(try Self.text(managed.appendingPathComponent("pid").path)))
            )
            let agentBin = try #require(WendyE2EEnvironment.agentBinDirectory)
            try Self.requireManagedAgent(pid, run: root.path, executable: agentBin + "/wendy-agent")
            let packet = Self.packet
            try Self.privatePath(packet, type: .typeDirectory, mode: 0o700)
            for (file, digest) in [
                "packet.sha256": "60fe71db8139016fe6eba1623d903ae5b41b81f4c30487ca4e597af51c7ce1c9",
                "v4l2-feed.py": "df9dcceb32408b91e2c097a58b70ae2b0b807e6067eea60900c787dfb198a74c",
                "pixels.py": "b0e96f5d25aa27841425d96325a528a448fc9e7313c003914d96d5996acd0782",
            ] { try await Self.pin(cli, packet.appendingPathComponent(file), digest) }
            return try Self.cameraOwner(journal: packet.appendingPathComponent("camera-owner.json"), agent: pid)
        }

        static func cameraOwner(journal: URL, agent pid: Int32) throws -> MediaJSON {
            try privatePath(journal.deletingLastPathComponent(), type: .typeDirectory, mode: 0o700)
            try Self.privatePath(journal, type: .typeRegular, mode: 0o600)
            guard case .object(var owner) = try MediaJSON.read(journal) else {
                throw MediaEvidenceError("Invalid owner journal")
            }
            let node = try Self.nodeStat()
            let label = try #require(owner["label"]).text
            let boot = try #require(owner["boot"]).text
            let sys = "/sys/class/video4linux/video63"
            try mediaRequire(
                label.wholeMatch(of: /WdyCam[0-9a-f]{8}/) != nil
                    && UUID(uuidString: boot)?.uuidString.lowercased() == boot
                    && boot == Self.text("/proc/sys/kernel/random/boot_id")
                    && label == Self.text(sys + "/name")
                    && owner["moduleSHA256"]
                        == .string(
                            "ea0cfa81ed5b3b823b3388b8134a6cef15838a094b0281df13ae9bc96fa39b47"
                        )
                    && owner["sysDev"] == .string(try Self.text(sys + "/dev")),
                "Device owner differs from live guest"
            )
            owner["agent"] = .integer(Int64(pid))
            owner["agentBirth"] = .integer(try Self.identity(pid).birth)
            owner["nodeInode"] = .integer(Int64(node.st_ino))
            _ = try Self.verifiedNode(owner: .object(owner))
            return .object(owner)
        }

        func idle() async throws {
            let deadline = ContinuousClock.now + .seconds(6)
            while true {
                let found = try Self.holders()
                if found.isEmpty { return }
                try mediaRequire(ContinuousClock.now < deadline, "Camera still held by \(found)")
                try await Task.sleep(for: .milliseconds(100))
            }
        }

        func before(_ cli: WendyE2ESession, agent: WendyE2ESession) async throws {
            try mediaRequire(
                agent.machine.isLocal && agent.machine.os == .linux,
                "Expected local Linux Agent"
            )
            let owner = try await binding(cli)
            guard mkdir(work.path, 0o700) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            try await idle()
            let list = try await data(cli, ["episodes"])
            try mediaRequire(
                list["episodes"] == .array([]) && list["in_progress"] == .array([]),
                "Occupied episode inventory"
            )
            if inference {
                let campaigns = try await data(cli, ["campaign", "list"])
                try mediaRequire(
                    campaigns["campaigns"].optionalRows.isEmpty,
                    "Occupied campaign inventory"
                )
                let stage = Self.detector.appendingPathComponent("stage_runtime.py")
                try Self.privatePath(Self.detector, type: .typeDirectory, mode: 0o700)
                try await Self.pin(
                    cli,
                    stage,
                    "1807f01131d2e011a7d8d4556ea4c320cb386014d06f6861280f4f24bf8fede7"
                )
                let cache = work.deletingLastPathComponent().appendingPathComponent(
                    "managed-agent/config/inference"
                )
                let parent = cache.deletingLastPathComponent()
                try mediaRequire(
                    parent.path == parent.resolvingSymlinksInPath().path
                        && !FileManager.default.contentsOfDirectory(atPath: parent.path).contains(
                            cache.lastPathComponent
                        ),
                    "Occupied or redirected inference cache"
                )
                try await run(
                    cli,
                    "/usr/bin/python3",
                    [
                        "-BI", stage.path,
                        Self.repo.appendingPathComponent("go/internal/agent/inference").path,
                        cache.path,
                    ],
                    seconds: 150
                )
                let projects = try FileManager.default.contentsOfDirectory(atPath: cache.path)
                    .filter { $0.hasPrefix("runtime-") }
                try mediaRequire(projects.count == 1, "Expected one staged inference project")
                try MediaJSON.string(cache.appendingPathComponent(projects[0]).path).store(
                    work.appendingPathComponent("project.json")
                )
            }
            try owner.store(marker)
        }

        func owner(_ cli: WendyE2ESession) async throws -> MediaJSON {
            let observed = try await binding(cli)
            try mediaRequire(observed == MediaJSON.read(marker), "Camera or managed Agent changed")
            return observed
        }

        static func text(_ path: String) throws -> String {
            try String(contentsOfFile: path, encoding: .utf8).trimmingCharacters(
                in: .whitespacesAndNewlines
            )
        }
        static func privatePath(_ url: URL, type: FileAttributeType, mode: Int) throws {
            let a = try FileManager.default.attributesOfItem(atPath: url.path)
            try mediaRequire(
                url.path == url.resolvingSymlinksInPath().path
                    && a[.type] as? FileAttributeType == type && a[.ownerAccountID] as? Int == 0
                    && a[.posixPermissions] as? Int == mode,
                "Unexpected ownership at \(url.path)"
            )
        }
        func camera(_ cli: WendyE2ESession, owner: MediaJSON, destination: URL) async throws {
            let listing = try await data(
                cli,
                ["sources", "--kind", "camera"],
                receipt: destination.appendingPathComponent("sources.json")
            )
            let source = try listing["sources"].rows.only("discovered camera")
            try mediaRequire(
                source["id"] == .string(Self.source) && source["name"] == owner["label"]
                    && source["kind"] == .string("camera") && source["healthy"] == .bool(true),
                "Expected healthy owned camera"
            )
        }
        func download(
            _ cli: WendyE2ESession,
            id: String,
            name: String,
            to dest: URL
        ) async throws -> MediaJSON {
            _ = try await data(
                cli,
                ["inspect", id],
                receipt: dest.appendingPathComponent("inspected.json")
            )
            _ = try await data(
                cli,
                ["download", id, "--output", "complete"],
                in: dest,
                receipt: dest.appendingPathComponent("download.json")
            )
            return try await MediaJSON.parse(
                TelemetryEpisodeFixture.verifyEnvelope(
                    cli,
                    work: dest,
                    episodeID: id,
                    name: name,
                    destination: "complete"
                )
            )
        }
    }

#endif
