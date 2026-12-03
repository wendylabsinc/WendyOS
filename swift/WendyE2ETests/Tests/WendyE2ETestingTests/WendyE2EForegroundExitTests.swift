#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    @testable import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite(.serialized) struct WendyE2EForegroundExitTests {
        private func all(_ child: WendyE2ELiveProcess) async throws -> String {
            var bytes: [UInt8] = []
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            while let next = try await child.readStdout(deadline: deadline) { bytes += next }
            return String(decoding: bytes, as: UTF8.self)
        }

        @Test
        func `zero exit distinguishes a clean child from a surviving grandchild`() async throws {
            for pty in [false, true] {
                let recorder = try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                )
                let session = try await WendyE2ESession.begin(for: .current, recorder: recorder)
                let observationDirectory = URL(fileURLWithPath: recorder.recordPath)
                    .deletingLastPathComponent()
                let mode: WendyE2EProcessMode = pty ? .pty(rows: 45, columns: 140) : .pipes
                // Each clean leader has really waited for a child; do not mistake the
                // leader's own pinned zombie for an un-reaped descendant.
                for _ in 0..<3 {
                    try await session.withProcess(
                        executable: "/bin/sh",
                        arguments: ["-c", "sleep .02; printf clean"],
                        mode: mode,
                        timeoutSeconds: 4,
                        recording: .privateCommand
                    ) { child in
                        #expect(try await all(child) == "clean")
                        let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
                        #expect(exit.isSuccess && exit.descendantCleanupRequired == false)
                        try exit.requireCleanForegroundExit()
                        #expect(kill(exit.pid, 0) == -1 && errno == ESRCH)
                    }
                }
                try await session.withProcess(
                    executable: "/bin/sh",
                    arguments: [
                        "-c",
                        #"trap '' HUP; sleep 30 & printf '%s\n' "$!"; IFS= read -r line; exit 0"#,
                    ],
                    mode: mode,
                    timeoutSeconds: 4,
                    recording: .privateCommand
                ) { child in
                    var text = ""
                    let deadline = ContinuousClock.now.advanced(by: .seconds(2))
                    // Match the byte delimiter: CRLF is one Swift Character.
                    while !text.utf8.contains(10) {
                        let bytes = try #require(await child.readStdout(deadline: deadline))
                        text += String(decoding: bytes, as: UTF8.self)
                    }
                    let descendant = try #require(
                        Int32(text.trimmingCharacters(in: .whitespacesAndNewlines))
                    )
                    #expect(kill(descendant, 0) == 0)
                    try await child.write([10], deadline: deadline)
                    _ = try await all(child)
                    let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
                    // Preserve normal cleanup success for callers which permit it.
                    #expect(exit.code == 0 && exit.signal == 0 && !exit.timedOut && exit.isSuccess)
                    #expect(exit.descendantCleanupRequired == true)
                    #expect(throws: WendyE2ELiveProcessError.descendantCleanupRequired) {
                        try exit.requireCleanForegroundExit()
                    }
                    try await child.cleanup()
                    #expect(try await child.wait(deadline: .now.advanced(by: .seconds(1))) == exit)
                    #expect(kill(exit.pid, 0) == -1 && errno == ESRCH)
                    #expect(kill(descendant, 0) == -1 && errno == ESRCH)
                    // Metadata-only cleanup proof; keep the private command/streams
                    // out of persistent recordings just as ordinary private runs do.
                    let observation: [String: Any] = [
                        "mode": pty ? "pty" : "pipes", "leaderPID": exit.pid,
                        "descendantPID": descendant, "exitCode": exit.code,
                        "exitSignal": exit.signal, "timedOut": exit.timedOut,
                        "descendantCleanupRequired": exit.descendantCleanupRequired.map {
                            String($0)
                        } ?? "indeterminate",
                        "leaderAbsentAfterWait": kill(exit.pid, 0) == -1 && errno == ESRCH,
                        "descendantAbsentAfterWait": kill(descendant, 0) == -1 && errno == ESRCH,
                    ]
                    try JSONSerialization.data(
                        withJSONObject: observation,
                        options: [.prettyPrinted, .sortedKeys]
                    )
                    .write(
                        to: observationDirectory.appendingPathComponent(
                            pty ? "pty-cleanup.json" : "pipes-cleanup.json"
                        )
                    )
                }
                let log = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
                #expect(log.contains("descendantCleanupRequired=false"))
                #expect(log.contains("descendantCleanupRequired=true"))
                #expect(!log.contains("sleep 30") && !log.contains("sleep .02"))
            }
        }

        @Test func `legacy and indeterminate observations cannot claim strict success`() throws {
            let old = try JSONDecoder().decode(
                WendyOwnedExit.self,
                from: Data(#"{"pid":1,"code":0,"signal":0,"timedOut":false}"#.utf8)
            )
            #expect(old.descendantCleanupRequired == nil)
            let legacy = WendyE2EProcessExit(
                pid: old.pid,
                code: old.code,
                signal: old.signal,
                timedOut: old.timedOut
            )
            #expect(legacy.isSuccess && legacy.descendantCleanupRequired == nil)
            #expect(throws: WendyE2ELiveProcessError.descendantObservationIndeterminate) {
                try legacy.requireCleanForegroundExit()
            }
            let failed = WendyE2EProcessExit(
                pid: 1,
                code: 7,
                signal: 0,
                timedOut: false,
                descendantCleanupRequired: false
            )
            #expect(
                throws: WendyE2ELiveProcessError.uncleanForegroundExit(
                    code: 7,
                    signal: 0,
                    timedOut: false
                )
            ) {
                try failed.requireCleanForegroundExit()
            }
            for required in [false, true] {
                let receipt = WendyOwnedExit(
                    pid: 1,
                    code: 0,
                    signal: 0,
                    timedOut: false,
                    descendantCleanupRequired: required
                )
                let decoded = try JSONDecoder().decode(
                    WendyOwnedExit.self,
                    from: JSONEncoder().encode(receipt)
                )
                #expect(decoded.descendantCleanupRequired == required)
            }
        }

        @Test func `foreground run and private recorder propagate the same observation`()
            async throws
        {
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let session = try await WendyE2ESession.begin(for: .current, recorder: recorder)
            let clean = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", "exit 0"],
                timeoutSeconds: 3,
                recording: .privateCommand
            )
            #expect(clean.status.isSuccess && clean.descendantCleanupRequired == false)
            let dirty = try await session.run(
                executable: "/bin/sh",
                arguments: ["-c", #"sleep 30 & printf '%s' "$!"; exit 0"#],
                timeoutSeconds: 3,
                recording: .privateCommand
            )
            #expect(dirty.status.isSuccess && dirty.descendantCleanupRequired == true)
            let descendant = try #require(Int32(dirty.stdout))
            #expect(kill(descendant, 0) == -1 && errno == ESRCH)
            let log = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            #expect(
                log.contains("descendantCleanupRequired=false")
                    && log.contains("descendantCleanupRequired=true")
            )
            #expect(!log.contains("sleep 30"))
        }
    }
#endif
