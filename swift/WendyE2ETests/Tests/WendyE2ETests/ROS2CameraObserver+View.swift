import Foundation
import Testing
import WendyE2ETesting

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

extension ROS2CameraObserver {
    func view(reopen: Bool, helper: String) async throws -> [[Int]] {
        #if os(Linux) || os(macOS)
            struct Selection: Decodable {
                let id: Int
                let stable_id: String
            }
            let camera = try JSONDecoder().decode(
                Selection.self,
                from: Data(contentsOf: directory.appendingPathComponent("camera.json"))
            )
            let tag = reopen ? "reopen" : "view"
            let selector =
                reopen ? ["--stable-id", camera.stable_id] : ["--id", String(camera.id)]
            let viewer =
                ["wendy", "--device", "127.0.0.1:50051", "device", "camera", "view"]
                + selector + ["--stdout", "--json"]
            let decoder = [
                "gst-launch-1.0", "-q", "fdsrc", "!", "tee", "name=t", "!", "queue", "!",
                "filesink",
                "location=" + directory.appendingPathComponent(tag + ".h264").path,
                "t.", "!", "queue", "!", "typefind", "!", "h264parse", "!", "openh264dec", "!",
                "videoconvert", "!", "video/x-raw,format=GRAY8,width=320,height=240", "!", "fdsink",
                "fd=1", "sync=false",
            ]
            let fifo = directory.appendingPathComponent(tag + ".fifo").path
            guard mkfifo(fifo, 0o600) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            defer {
                if unlink(fifo) != 0 { Issue.record("Could not remove ROS camera stream FIFO") }
            }
            if reopen { try await cli.sh("\(helper) phase-2") }

            // Both children exec in place. SIGINT targets the public CLI and EOF flushes its decoder.
            let write =
                #"fifo=$1; err=$2; shift 2; set -C; exec 2>"$err"; set +C; exec "$@" >"$fifo""#
            let read = #"fifo=$1; err=$2; shift 2; set -C; exec "$@" 2>"$err" <"$fifo""#
            return try await withViewProcess(tag, argv: viewer, shell: write, fifo: fifo) { view in
                try await withViewProcess(tag + "-decoder", argv: decoder, shell: read, fifo: fifo)
                { decoded in
                    var pending = Data()
                    var seen: [[Int]] = []
                    for phase in (reopen ? [2] : [0, 1]) {
                        if phase == 1 { try await cli.sh("\(helper) phase-1") }
                        let deadline = ContinuousClock.now + .seconds(45)
                        while true {
                            while pending.count < ROS2Exposure.size {
                                let chunk = try await decoded.readStdout(deadline: deadline)
                                pending.append(
                                    contentsOf: try #require(chunk, "Camera stream ended early")
                                )
                            }
                            let frame = pending.prefix(ROS2Exposure.size)
                            let observed = try ROS2Exposure(frame)
                            pending.removeFirst(ROS2Exposure.size)
                            if observed.phase == phase {
                                try frame.write(
                                    to: directory.appendingPathComponent("phase-\(phase).gray"),
                                    options: .withoutOverwriting
                                )
                                seen.append([phase, observed.sequence])
                                break
                            }
                            try #require(ContinuousClock.now < deadline, "Camera phase timed out")
                        }
                    }
                    let deadline = ContinuousClock.now + .seconds(12)
                    try await view.signal(SIGINT, deadline: deadline)
                    var remaining = pending.count
                    while let chunk = try await decoded.readStdout(deadline: deadline) {
                        remaining += chunk.count
                    }
                    let decoderExit = try await decoded.wait(deadline: deadline)
                    try #require(
                        !decoderExit.timedOut && decoderExit.signal == 0 && decoderExit.code == 0
                    )
                    try #require(
                        remaining.isMultiple(of: ROS2Exposure.size),
                        "Partial final camera frame"
                    )
                    let exit = try await view.wait(deadline: .now + .seconds(3))
                    let diagnostic = try String(
                        contentsOf: directory.appendingPathComponent(tag + ".stderr"),
                        encoding: .utf8
                    )
                    struct Diagnostic: Decodable {
                        struct Detail: Decodable { let code: String }
                        let error: Detail
                    }
                    let codes = try diagnostic.split(separator: "\n").filter {
                        $0.hasPrefix(#"{"error":"#)
                    }.map {
                        try JSONDecoder().decode(Diagnostic.self, from: Data($0.utf8)).error.code
                    }
                    try #require(!exit.timedOut && exit.signal == 0)
                    try #require(
                        (exit.code == 0 && codes.isEmpty)
                            || (exit.code == 1 && codes == ["context_canceled"]),
                        "Unexpected ROS camera viewer exit"
                    )
                    return seen
                }
            }
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    #if os(Linux) || os(macOS)
        private func withViewProcess<T: Sendable>(
            _ tag: String,
            argv: [String],
            shell: String,
            fifo: String,
            body: @Sendable (WendyE2ELiveProcess) async throws -> T
        ) async throws -> T {
            let prefix = directory.appendingPathComponent(tag).path
            try JSONEncoder().encode(argv).write(
                to: URL(fileURLWithPath: prefix + "-argv.json"),
                options: .withoutOverwriting
            )
            try Data().write(
                to: URL(fileURLWithPath: prefix + ".stdout"),
                options: .withoutOverwriting
            )
            return try await cli.withProcess(
                executable: "/bin/sh",
                arguments: ["-c", shell, tag, fifo, prefix + ".stderr"] + argv,
                capture: .streaming,
                timeoutSeconds: 115
            ) { process in
                func saveExit() async throws {
                    let exit = try await process.wait(deadline: .now + .seconds(2))
                    let status = exit.signal == 0 ? exit.code : -exit.signal
                    try JSONEncoder().encode(status).write(
                        to: URL(fileURLWithPath: prefix + "-exit.json"),
                        options: .withoutOverwriting
                    )
                }
                let result: T
                do {
                    try await process.closeStdin()
                    result = try await body(process)
                } catch {
                    do {
                        try await process.cleanup()
                        try await saveExit()
                    } catch {
                        Issue.record("ROS camera child cleanup or exit receipt failed: \(error)")
                    }
                    throw error
                }
                try await saveExit()
                return result
            }
        }
    #endif
}
