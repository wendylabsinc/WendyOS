import Foundation

struct IPCameraFrames: Codable {
    let count: Int
    let phases: [Int]

    init(_ data: Data) throws {
        let size = 320 * 240 * 3 / 2
        guard !data.isEmpty, data.count.isMultiple(of: size) else {
            throw V4L2Frame.InvalidFrame("Empty or partial network camera frame")
        }
        var sequence: [Int] = []
        for offset in stride(from: 0, to: data.count, by: size) {
            let frame = data.subdata(in: offset..<(offset + size))
            let match = try V4L2Frame.match(frame, format: .i420)
            guard match.toggle == 0 else {
                throw V4L2Frame.InvalidFrame("Unexpected camera exposure")
            }
            if sequence.last != match.phase {
                if let previous = sequence.last, match.phase != (previous + 1) % 4 {
                    throw V4L2Frame.InvalidFrame("Out-of-order network camera frame")
                }
                sequence.append(match.phase)
            }
        }
        guard sequence.count >= 3 else {
            throw V4L2Frame.InvalidFrame("Stationary or insufficient network camera frames")
        }
        count = data.count / size
        phases = sequence
    }
}

#if os(Linux) || os(macOS)
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    func cameraViewerStopped(code: Int32, signal: Int32, timedOut: Bool, diagnostic: String) -> Bool
    {
        guard !timedOut else { return false }
        if signal != 0 { return signal == SIGINT }
        if code == 0 || code == 130 { return true }
        let text = diagnostic.lowercased()
        return code == 1 && (text.contains("context canceled") || text.contains("context_canceled"))
    }
#endif

#if os(Linux)
    import Testing
    import WendyE2ETesting

    extension IPCameraFixture {
        func view(_ stable: String, id: Int) async throws {
            let row = try record(id)
            try mediaRequire(
                stable == "ip-mac:" + Self.mac
                    && MediaEpisodeFixture.text(intent.path) == String(id)
                    && row["streamSub"] == .string("/camera/overview")
                    && row["streamSub"] == row["streamMain"]
                    && row["onvifAddr"] == .string("http://192.0.2.2/onvif/device_service"),
                "Unexpected camera profile"
            )
            let dir = URL(fileURLWithPath: try #require(cli.recorder?.testDirectoryPath))
            let encoded = dir.appendingPathComponent("network-camera.h264")
            let decoded = dir.appendingPathComponent("network-camera.i420")
            let bytes = try await cli.withProcess(
                executable: binary,
                arguments: [
                    "--device", target, "device", "camera", "view", "--stable-id", stable,
                    "--non-interactive", "--stdout",
                ],
                capture: .streaming,
                timeoutSeconds: 24
            ) { viewer in
                try await viewer.closeStdin()
                var stream = Data()
                func append(_ chunk: [UInt8]) throws {
                    try mediaRequire(
                        chunk.count < 4 * 1024 * 1024 - stream.count,
                        "Unexpected camera stream length"
                    )
                    stream.append(contentsOf: chunk)
                }
                let first = try await viewer.readStdout(deadline: .now + .seconds(15))
                try append(try #require(first, "Camera viewer ended before producing video"))
                try await Task.sleep(for: .seconds(3))
                let end = ContinuousClock.now + .seconds(6)
                try await viewer.signal(SIGINT, deadline: end)
                while let chunk = try await viewer.readStdout(deadline: end) { try append(chunk) }
                let exit = try await viewer.wait(deadline: end)
                let diagnostic = String(decoding: try await viewer.stderrSnapshot(), as: UTF8.self)
                try mediaRequire(
                    cameraViewerStopped(
                        code: exit.code,
                        signal: exit.signal,
                        timedOut: exit.timedOut,
                        diagnostic: diagnostic
                    ),
                    "Unexpected camera viewer termination"
                )
                return stream
            }
            try bytes.write(to: encoded, options: .withoutOverwriting)
            let decode = try await cli.run(
                executable: "/usr/bin/env",
                arguments: [
                    "gst-launch-1.0", "-q", "filesrc", "location=" + encoded.path, "!", "typefind",
                    "!", "h264parse", "!",
                    "video/x-h264,stream-format=byte-stream,alignment=au", "!", "openh264dec", "!",
                    "video/x-raw,format=I420",
                    "!", "filesink", "location=" + decoded.path, "sync=false",
                ],
                timeoutSeconds: 12
            )
            try decode.requireSuccess()
            let frames = try IPCameraFrames(Data(contentsOf: decoded))
            try JSONEncoder().encode(frames).write(
                to: dir.appendingPathComponent("network-camera.json"),
                options: .withoutOverwriting
            )
        }
    }
#endif
