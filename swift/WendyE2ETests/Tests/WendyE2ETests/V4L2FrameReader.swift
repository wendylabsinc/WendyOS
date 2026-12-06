#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    actor V4L2FrameReader {
        let stream: WendyE2ELiveProcess
        let format: V4L2Frame.Format
        let fixture: MediaEpisodeFixture
        let cli: WendyE2ESession
        private var pending = Data()

        init(
            stream: WendyE2ELiveProcess,
            format: V4L2Frame.Format,
            fixture: MediaEpisodeFixture,
            cli: WendyE2ESession
        ) {
            self.stream = stream
            self.format = format
            self.fixture = fixture
            self.cli = cli
        }

        private var size: Int { format == .yuyv ? 153600 : 115200 }

        private func next(
            phase: Int,
            deadline: ContinuousClock.Instant
        ) async throws -> (Data, V4L2Frame.Match)? {
            while pending.count < size {
                guard let chunk = try await stream.readStdout(deadline: deadline) else {
                    try mediaRequire(pending.isEmpty, "Truncated final \(format) frame")
                    return nil
                }
                pending.append(contentsOf: chunk)
            }
            try mediaRequire(
                ContinuousClock.now < deadline,
                "Frame deadline expired for phase \(phase)"
            )
            let frame = Data(pending.prefix(size))
            pending.removeFirst(size)
            let match = try V4L2Frame.match(frame, format: format)
            try mediaRequire(match.phase <= phase, "Received a future camera phase")
            return (frame, match)
        }

        func observe(phase: Int) async throws -> MediaJSON {
            let deadline = ContinuousClock.now + .seconds(22)
            var seen: [String: MediaJSON] = [:]
            while seen.count != 2 {
                guard let (frame, match) = try await next(phase: phase, deadline: deadline) else {
                    throw MediaEvidenceError("Early EOF for \(format) phase \(phase)")
                }
                let key = String(match.toggle)
                guard match.phase == phase, seen[key] == nil else { continue }
                let directory = try #require(cli.recorder?.testDirectoryPath)
                let suffix = format == .yuyv ? "yuyv" : "i420"
                let file = URL(fileURLWithPath: directory).appendingPathComponent(
                    "v4l2-\(phase)-\(key).\(suffix)"
                )
                try frame.write(to: file, options: .withoutOverwriting)
                switch format {
                case .i420: seen[key] = .array(match.means.map(MediaJSON.number))
                case .yuyv:
                    seen[key] = .string(try await fixture.hash(cli, file))
                }
            }
            return .object(seen)
        }

        func drain(phase: Int, deadline: ContinuousClock.Instant) async throws {
            while try await next(phase: phase, deadline: deadline) != nil {}
        }
    }
#endif
