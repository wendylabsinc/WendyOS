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
        let topic: String

        init(_ cli: WendyE2ESession, app: String, helper: String) throws {
            self.cli = cli
            self.app = app
            self.helper = helper
            let camera = try ROS2CameraObserver(cli, app: app)
            directory = camera.directory
            topic = camera.topic
        }

        func record() async throws {
            try await cli.sh("\(helper) find-camera")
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
                    try await cli.sh("\(helper) recording")
                    func view(_ step: String) async throws -> [[Int]] {
                        try await cli.sh("\(helper) \(step)") { result in
                            try result.requireSuccess()
                            return try JSONDecoder().decode(
                                [[Int]].self,
                                from: Data(result.stdout.utf8)
                            )
                        }
                    }
                    let first = try await view("view-camera")
                    let second = try await view("reopen-camera")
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
                try #require(
                    !exit.timedOut && exit.signal == 0 && exit.code == 0,
                    "Public bag recorder failed to finalize after SIGINT"
                )
                try JSONEncoder().encode(seen).write(
                    to: directory.appendingPathComponent("viewed.json"),
                    options: .withoutOverwriting
                )
            }
        }
    }
#endif
