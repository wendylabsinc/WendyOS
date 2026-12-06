#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CLocalChatPlatform
    import CameraDevice
    import Foundation
    import Testing
    import WendyE2ETesting
    import Glibc

    extension MediaEpisodeFixture {
        static func verifiedNode(owner: MediaJSON) throws -> stat {
            let path = "/sys/class/video4linux/video63"
            let dev = try text(path + "/dev")
            let label = try owner["label"].text
            let live = try nodeStat()
            try mediaRequire(
                String(wendy_camera_minor(UInt64(live.st_rdev)))
                    == dev.split(separator: ":").last.map(String.init)
                    && wendy_camera_major(UInt64(live.st_rdev)) == 81,
                "Device numbers differ from sysfs"
            )
            try mediaRequire(
                try FileManager.default.contentsOfDirectory(atPath: "/sys/class/video4linux") == [
                    "video63"
                ] && text(path + "/name") == label && dev.hasPrefix("81:")
                    && owner["sysDev"] == .string(dev) && sameFile(path, "/sys/dev/char/" + dev)
                    && text("/sys/module/v4l2loopback/version") == "0.15.4"
                    && UInt64(live.st_ino) == UInt64(try owner["nodeInode"].int),
                "Camera no longer matches its owner"
            )
            return live
        }
        static func openCamera(owner: MediaJSON, output: Bool) throws -> Int32 {
            let live = try verifiedNode(owner: owner)
            let label = try owner["label"].text
            let fd = wendy_open_episode_camera(
                label,
                UInt64(live.st_ino),
                UInt64(live.st_rdev),
                output ? 1 : 0
            )
            guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            return fd
        }

        static func feedCommand(_ mode: String, owner: MediaJSON) throws -> [String] {
            let node = try verifiedNode(owner: owner)
            let tool = try URL(fileURLWithPath: WendyE2ESession.processRunnerPath()).deletingLastPathComponent()
                .appendingPathComponent("swift-e2e-testing")
            return [tool.path, "v4l2-feed", mode, try owner["label"].text, String(node.st_ino), String(node.st_rdev)]
        }

        struct PhaseFeeder {
            let process: WendyE2ELiveProcess
            let identity: ProcessIdentity
            func advance(_ phase: Int) async throws {
                try mediaRequire((1...3).contains(phase), "Unexpected feeder phase")
                try await process.write([UInt8(ascii: "0") + UInt8(phase)], deadline: .now + .seconds(5))
            }
        }

        func withPhaseFeeder(
            _ cli: WendyE2ESession,
            owner: MediaJSON,
            _ body: (PhaseFeeder) async throws -> Void
        ) async throws {
            let argv = try Self.feedCommand("phase-feed", owner: owner)
            let child = try await cli.startProcess(executable: argv[0], arguments: Array(argv.dropFirst()), timeoutSeconds: 145)
            do {
                var ready = Data()
                let deadline = ContinuousClock.now + .seconds(5)
                while ready.last != 10, let part = try await child.readStdout(deadline: deadline) {
                    ready.append(contentsOf: part)
                    try mediaRequire(ready.count <= 256, "Oversized feeder readiness")
                }
                try mediaRequire(
                    ready.last == 10 && (try MediaJSON.parse(ready)) == .object(["firstWrite": .integer(153600)]),
                    "Writer failed first complete frame"
                )
                let identity = try await Self.identity(child.pid)
                try event(["writerPID": identity.pid, "readiness": String(decoding: ready.dropLast(), as: UTF8.self)])
                try ready.write(to: work.appendingPathComponent("writer.ready"), options: .withoutOverwriting)
                try Data("\(identity.pid)\n".utf8).write(to: work.appendingPathComponent("writer.pid"), options: .withoutOverwriting)
                try await body(PhaseFeeder(process: child, identity: identity))
                try await child.closeStdin()
                let exit = try await child.wait(deadline: .now + .seconds(5))
                try event(["writerPID": identity.pid, "exit": exit.code])
                try exit.requireCleanForegroundExit()
            } catch {
                do { try await child.cleanup() } catch let cleanupError { Issue.record("Feeder termination: \(cleanupError)") }
                do {
                    try await Data(child.stderrSnapshot()).write(to: work.appendingPathComponent("writer.stderr"), options: .withoutOverwriting)
                } catch let diagnostic { Issue.record("Feeder diagnostics: \(diagnostic)") }
                if error is CancellationError { try event(["writerCancelled": true]) }
                throw error
            }
            try await child.cleanup()
            try await Data(child.stderrSnapshot()).write(to: work.appendingPathComponent("writer.stderr"), options: .withoutOverwriting)
        }

        /// One readiness acknowledgement proves only the first buffer was written. On a
        /// reused node, wait for the qualified writer to refill the whole ring after S_FMT.
        /// Its only writes between readiness and a phase change are complete YUYV frames.
        func awaitFreshInput(from writer: ProcessIdentity) async throws {
            let frameBytes = 153600
            let count = try #require(
                Int(try Self.text("/sys/module/v4l2loopback/parameters/max_buffers"))
            )
            try mediaRequire((1...32).contains(count), "Unexpected virtual camera buffer count")
            func counters() throws -> (bytes: Int, calls: Int) {
                try mediaRequire(
                    Self.identity(writer.pid) == writer,
                    "Phase writer identity changed"
                )
                var values: [String: Int] = [:]
                for line in try Self.text("/proc/\(writer.pid)/io").split(separator: "\n") {
                    let fields = line.split(whereSeparator: \.isWhitespace)
                    if fields.count == 2 { values[String(fields[0])] = Int(fields[1]) }
                }
                return (try #require(values["wchar:"]), try #require(values["syscw:"]))
            }
            let start = try counters()
            let deadline = ContinuousClock.now + .seconds(5)
            repeat {
                try await Task.sleep(for: .milliseconds(50))
                let now = try counters()
                let calls = now.calls - start.calls
                let bytes = now.bytes - start.bytes
                if calls > count && bytes / frameBytes == calls && bytes % frameBytes == 0 {
                    try mediaRequire(
                        Self.identity(writer.pid) == writer,
                        "Phase writer changed during refill"
                    )
                    try event([
                        "inputBufferCapacity": count, "freshFrameWrites": calls,
                        "freshFrameBytes": bytes, "writer": writer.receipt,
                    ])
                    return
                }
            } while ContinuousClock.now < deadline
            throw MediaEvidenceError(
                "No complete fresh phase-zero input across the camera buffer ring"
            )
        }

        func observeRaw(
            _ cli: WendyE2ESession,
            owner: MediaJSON,
            writer: ProcessIdentity,
            phase: Int
        ) async throws {
            let fd = try Self.openCamera(owner: owner, output: false)
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? handle.close() }
            try await onlyHolders([writer, try Self.identity(getpid())])
            let patterns = (0..<4).map { phase in (0..<2).map { V4L2Frame.rawPattern(phase, $0) } }
            let deadline = ContinuousClock.now + .seconds(6)
            var seen: [String: String] = [:]
            var frame = Data(count: 153600)
            while seen.count != 2 && ContinuousClock.now < deadline {
                let n = frame.withUnsafeMutableBytes { read(fd, $0.baseAddress, $0.count) }
                if n < 0 && errno == EAGAIN {
                    try await Task.sleep(for: .milliseconds(20))
                    continue
                }
                try mediaRequire(n == 153600, "Partial raw camera frame")
                guard let actual = patterns.firstIndex(where: { $0.contains(frame) }),
                    let toggle = patterns[actual].firstIndex(of: frame)
                else { throw MediaEvidenceError("Unknown raw input frame") }
                try mediaRequire(
                    actual <= phase && (seen.isEmpty || actual == phase),
                    "Future or regressing raw phase"
                )
                if actual == phase && seen[String(toggle)] == nil {
                    let file = work.appendingPathComponent("observed-\(phase)-\(toggle).yuyv")
                    try frame.write(to: file, options: .withoutOverwriting)
                    defer {
                        do { try FileManager.default.removeItem(at: file) } catch {
                            Issue.record("Raw frame cleanup: \(error)")
                        }
                    }
                    seen[String(toggle)] = try await hash(cli, file)
                }
            }
            try mediaRequire(seen.count == 2, "Did not observe both raw phase \(phase) inputs")
            try event(["observedPhase": phase, "rawSHA256": seen])
            try handle.close()
            try await onlyHolders([writer])
        }

        func hash(_ cli: WendyE2ESession, _ file: URL) async throws -> String {
            let out = try await run(cli, "/usr/bin/sha256sum", [file.path])
            guard let digest = out.split(separator: " ").first,
                digest.wholeMatch(of: /[0-9a-f]{64}/) != nil
            else {
                throw MediaEvidenceError("Malformed sha256sum result for \(file.path)")
            }
            return String(digest)
        }
    }

    /// A switch returns the CLOCK_BOOTTIME stamp sampled immediately before the first successful
    /// full write of that picture. The camera keeps receiving frames while the CLI and detector run.
    actor EpisodePhotos {
        static let pins = [
            "negative": "645b80150974a638bff69dd39621b06f52fa1d14d1a876e4c704f5400fecffdd",
            "positive": "85dccfdbe17c85de7f7fe341de01c3995e83ed5f64073c3966ed82b3035927bb",
        ]
        let fixture: MediaEpisodeFixture
        let frames: [String: Data]
        private let camera: FileHandle
        private var phase = "negative"
        private var first: Int64?

        init(cli: WendyE2ESession, fixture: MediaEpisodeFixture, owner: MediaJSON) async throws {
            self.fixture = fixture
            var pictures: [String: Data] = [:]
            for (name, pin) in Self.pins {
                let url = MediaEpisodeFixture.detector.appendingPathComponent(
                    "assets/photos/\(name).yuyv"
                )
                try await MediaEpisodeFixture.pin(cli, url, pin)
                let data = try Data(contentsOf: url)
                try mediaRequire(data.count == 153600, "Wrong COCO input dimensions")
                pictures[name] = data
            }
            frames = pictures
            camera = FileHandle(
                fileDescriptor: try MediaEpisodeFixture.openCamera(owner: owner, output: true),
                closeOnDealloc: true
            )
        }

        private func writeFrame() throws {
            let frame = try #require(frames[phase])
            let stamp = try MediaEpisodeFixture.bootNanos()
            let n = frame.withUnsafeBytes { write(camera.fileDescriptor, $0.baseAddress, $0.count) }
            try mediaRequire(n == frame.count, "Short \(phase) V4L2 write (\(n), errno \(errno))")
            if first == nil {
                first = stamp
                try fixture.event(["phase": phase, "firstWriteBootNanos": stamp])
            }
        }
        func show(_ picture: String) throws -> Int64 {
            if picture != phase {
                phase = picture
                first = nil
            }
            if first == nil { try writeFrame() }
            return try #require(first)
        }

        func withFeed(_ body: @escaping @Sendable () async throws -> Void) async throws {
            _ = try show("negative")
            defer {
                do { try camera.close() } catch { Issue.record("Photo writer close: \(error)") }
            }
            try await withThrowingTaskGroup(of: Void.self) { group in
                group.addTask {
                    while true {
                        try await Task.sleep(for: .milliseconds(100))
                        try await self.writeFrame()
                    }
                }
                group.addTask {
                    try await Task.sleep(for: .seconds(240))
                    throw MediaEvidenceError("Camera inference capture exceeded 240 seconds")
                }
                group.addTask { try await body() }
                defer { group.cancelAll() }
                _ = try await group.next()
            }
        }
    }

#endif
