#if os(macOS) || os(Linux)
    import Foundation
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif
    import Testing
    import WendyE2ETesting

    struct ROS2BagObserver {
        let cli: WendyE2ESession
        let app: String
        let helper: String
        let directory: URL
        let camera: ROS2CameraObserver
        var topic: String { camera.topic }

        init(_ cli: WendyE2ESession, app: String, helper: String) throws {
            self.cli = cli
            self.app = app
            self.helper = helper
            camera = try ROS2CameraObserver(cli, app: app)
            directory = camera.directory
        }

        func record() async throws {
            try await camera.observePeer(.present)
            // The Humble peer is receiving. Ask the Agent to reconcile its graph before
            // the ordinary inventory poll checks the exact topic, stable ID and node.
            let refresh = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["wendy", "--device", "127.0.0.1:50051", "device", "camera", "list", "--refresh", "--json"],
                timeoutSeconds: 30, requireUTF8: true
            )
            try refresh.requireSuccess()
            try await cli.sh("\(helper) find-bag-camera")
            let args = [
                "wendy", "--device", "127.0.0.1:50051", "device", "ros2", "bag", "record", topic,
                "--domain", "42", "--output", app, "--json=false",
            ]
            try JSONEncoder().encode(args).write(
                to: directory.appendingPathComponent("bag-record-argv.json"),
                options: .withoutOverwriting
            )
            // Keep the original file receipts even if a camera observation throws mid-recording.
            let prefix = directory.appendingPathComponent("bag-record").path
            let shell = #"set -C; out=$1; shift; exec "$@" > "$out.stdout" 2> "$out.stderr""#
            try await cli.withProcess(
                executable: "/bin/sh",
                arguments: ["-c", shell, "bag-record", prefix] + args,
                timeoutSeconds: 240
            ) { recorder in
                func saveExit(_ exit: WendyE2EProcessExit) throws {
                    let status = exit.signal == 0 ? exit.code : -exit.signal
                    try JSONEncoder().encode(status).write(
                        to: directory.appendingPathComponent("bag-record-exit.json"),
                        options: .withoutOverwriting
                    )
                }
                let seen: [[Int]]
                let exit: WendyE2EProcessExit
                do {
                    try await recorder.closeStdin()
                    try await camera.observePeer(.recording)
                    let first = try await camera.view(reopen: false, helper: helper)
                    let second = try await camera.view(reopen: true, helper: helper)
                    seen = first + second
                    try #require(seen.map(\.count) == [2, 2, 2] && seen.map(\.first) == [0, 1, 2])
                    try #require(seen[0][1] < seen[1][1] && seen[1][1] < seen[2][1])
                    let deadline = ContinuousClock.now + .seconds(35)
                    try await recorder.signal(SIGINT, deadline: deadline)
                    exit = try await recorder.wait(deadline: deadline)
                } catch {
                    do {
                        try await recorder.cleanup()
                        try saveExit(try await recorder.wait(deadline: .now + .seconds(2)))
                    } catch {
                        Issue.record("Bag recorder cleanup or exit receipt failed: \(error)")
                    }
                    throw error
                }
                try saveExit(exit)
                try #require(!exit.timedOut && exit.signal == 0, "Recorder timed out or died by signal")
                if exit.code != 0 {
                    let notice = "Recording \(topic) to bag \"\(app)\" on the device. Press ctrl-c to stop."
                    let stderr = try Data(contentsOf: directory.appendingPathComponent("bag-record.stderr"))
                    let stdout = try Data(contentsOf: directory.appendingPathComponent("bag-record.stdout"))
                    try #require(
                        exit.code == 1 && stdout.isEmpty && stderr == Data((notice + "\n✗ EOF\n").utf8),
                        "Unexpected recorder failure after SIGINT"
                    )
                }
                withKnownIssue(
                    "[WDY-4456 — Stopping a ROS bag recording with Ctrl-C reports EOF despite a valid finalized bag](https://linear.app/wendylabsinc/issue/WDY-4456/stopping-a-ros-bag-recording-with-ctrl-c-reports-eof-despite-a-valid)"
                ) {
                    #expect(exit.code == 0, "Public bag recorder should finalize after SIGINT")
                }
                try JSONEncoder().encode(seen).write(
                    to: directory.appendingPathComponent("viewed.json"),
                    options: .withoutOverwriting
                )
            }
        }
    }
#endif
