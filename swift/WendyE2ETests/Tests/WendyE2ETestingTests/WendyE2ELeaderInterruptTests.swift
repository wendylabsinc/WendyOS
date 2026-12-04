#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    @testable import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite(.serialized) struct WendyE2ELeaderInterruptTests {
        private func line(_ child: WendyE2ELiveProcess) async throws -> String {
            var bytes: [UInt8] = []
            let deadline = ContinuousClock.now.advanced(by: .seconds(2))
            while !bytes.contains(10) {
                bytes += try #require(await child.readStdout(deadline: deadline))
            }
            return String(decoding: bytes, as: UTF8.self).trimmingCharacters(
                in: .whitespacesAndNewlines
            )
        }

        @Test func `leader SIGINT distinguishes child teardown from automatic cleanup`()
            async throws
        {
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let session = try await WendyE2ESession.begin(for: .current, recorder: recorder)
            let directory = URL(fileURLWithPath: recorder.recordPath).deletingLastPathComponent()
            for pty in [false, true] {
                for leavesChild in [false, true] {
                    let handler =
                        leavesChild
                        ? "printf handled; exit 0"
                        : "printf handled; kill -TERM \"$kid\"; wait \"$kid\" 2>/dev/null || :; exit 0"
                    let script =
                        "trap '' HUP; trap '\(handler)' INT; sleep 60 & kid=$!; printf '%s\\n' \"$kid\"; wait \"$kid\" 2>/dev/null"
                    try await session.withProcess(
                        executable: "/bin/sh",
                        arguments: ["-c", script],
                        mode: pty ? .pty(rows: 45, columns: 140) : .pipes,
                        timeoutSeconds: 5,
                        recording: .privateCommand
                    ) { child in
                        let descendant = try #require(Int32(try await line(child)))
                        #expect(kill(descendant, 0) == 0)
                        try await child.signal(SIGINT, deadline: .now.advanced(by: .seconds(2)))
                        var output: [UInt8] = []
                        let deadline = ContinuousClock.now.advanced(by: .seconds(2))
                        while let bytes = try await child.readStdout(deadline: deadline) {
                            output += bytes
                        }
                        #expect(String(decoding: output, as: UTF8.self) == "handled")
                        let receipt = try await child.wait(deadline: deadline)
                        #expect(receipt.isSuccess)
                        #expect(receipt.descendantCleanupRequired == nil)
                        #expect(
                            receipt.descendantCleanupRequiredAfterLeaderInterrupt == leavesChild
                        )
                        #expect(throws: WendyE2ELiveProcessError.descendantObservationIndeterminate)
                        {
                            try receipt.requireCleanForegroundExit()
                        }
                        try await child.cleanup()
                        #expect(try await child.wait(deadline: deadline) == receipt)
                        #expect(kill(receipt.pid, 0) == -1 && errno == ESRCH)
                        #expect(kill(descendant, 0) == -1 && errno == ESRCH)
                        try JSONSerialization.data(
                            withJSONObject: [
                                "leaderPID": receipt.pid, "descendantPID": descendant,
                                "pty": pty,
                                "descendantCleanupRequiredAfterLeaderInterrupt": leavesChild,
                                "code": receipt.code, "signal": receipt.signal,
                                "leaderAbsentAfterWait": true, "descendantAbsentAfterWait": true,
                            ],
                            options: [.sortedKeys, .prettyPrinted]
                        ).write(
                            to: directory.appendingPathComponent(
                                "interrupt-\(pty ? "pty" : "pipes")-\(leavesChild ? "survivor" : "clean").json"
                            )
                        )
                    }
                }
            }
            let log = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            #expect(log.contains("descendantCleanupRequiredAfterLeaderInterrupt=false"))
            #expect(log.contains("descendantCleanupRequiredAfterLeaderInterrupt=true"))
            #expect(!log.contains("sleep 60") && !log.contains("printf handled"))
        }

        @Test func `interrupt followed by deadline or group termination stays indeterminate`()
            async throws
        {
            let session = try await WendyE2ESession.begin(for: .current)
            for intervention in ["timeout", "cleanup", "leader-term"] {
                let timeout = intervention == "timeout"
                try await session.withProcess(
                    executable: "/bin/sh",
                    arguments: [
                        "-c",
                        #"""
                        trap '' HUP
                        trap 'printf "handled\n"' INT
                        trap 'exit 0' TERM
                        sleep 60 & kid=$!
                        printf '%s\n' "$kid"
                        while :; do wait "$kid" || :; done
                        """#,
                    ],
                    timeoutSeconds: timeout ? 1 : 5,
                    terminationGraceSeconds: 0.1,
                    recording: .privateCommand
                ) { child in
                    let descendant = try #require(Int32(try await line(child)))
                    try await child.signal(SIGINT, deadline: .now.advanced(by: .seconds(2)))
                    #expect(try await line(child) == "handled")
                    if intervention == "cleanup" { try await child.cleanup() }
                    if intervention == "leader-term" {
                        try await child.signal(SIGTERM, deadline: .now.advanced(by: .seconds(2)))
                    }
                    let receipt = try await child.wait(deadline: .now.advanced(by: .seconds(3)))
                    #expect(receipt.timedOut == timeout)
                    #expect(receipt.descendantCleanupRequired == nil)
                    #expect(receipt.descendantCleanupRequiredAfterLeaderInterrupt == nil)
                    #expect(kill(receipt.pid, 0) == -1 && errno == ESRCH)
                    #expect(kill(descendant, 0) == -1 && errno == ESRCH)
                }
            }
        }

        @Test func `legacy receipts cannot claim an interrupt observation`() throws {
            let legacy = try JSONDecoder().decode(
                WendyOwnedExit.self,
                from: Data(
                    #"{"pid":1,"code":0,"signal":0,"timedOut":false,"descendantCleanupRequired":false}"#
                        .utf8
                )
            )
            #expect(legacy.descendantCleanupRequiredAfterLeaderInterrupt == nil)
            for fact in [false, true] {
                let receipt = WendyOwnedExit(
                    pid: 1,
                    code: 0,
                    signal: 0,
                    timedOut: false,
                    descendantCleanupRequiredAfterLeaderInterrupt: fact
                )
                #expect(
                    try JSONDecoder().decode(
                        WendyOwnedExit.self,
                        from: JSONEncoder().encode(receipt)
                    )
                    .descendantCleanupRequiredAfterLeaderInterrupt == fact
                )
            }
        }
    }
#endif
