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
                        // A stop requested after this observed natural exit must
                        // retain the receipt and its known-clean observation.
                        try await child.cleanup()
                        let afterCleanup = try await child.wait(
                            deadline: .now.advanced(by: .seconds(1))
                        )
                        #expect(afterCleanup == exit)
                        try afterCleanup.requireCleanForegroundExit()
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

        private func waitForSignalActors(in directory: URL) async throws -> Int32 {
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            while !["leader-up", "child-up"].allSatisfy({
                FileManager.default.fileExists(atPath: directory.appendingPathComponent($0).path)
            }) {
                try #require(.now < deadline, "Signal actors failed to acknowledge readiness")
                try await Task.sleep(for: .milliseconds(5))
            }
            let pid = try String(
                contentsOf: directory.appendingPathComponent("child-up"),
                encoding: .utf8
            )
            return try #require(Int32(pid))
        }

        @Test func `supervisor stop cannot turn a zero exit into a natural foreground success`()
            async throws
        {
            // Same fork/wait/TERM-acknowledgement behavior as the outside review,
            // expressed with standard shells for the always-on control.
            let script = #"""
                trap 'kill -TERM "$kid" 2>/dev/null || :; wait "$kid" || :; : > leader-terminated-by-supervisor; exit 0' TERM
                /bin/sh -c '
                    trap ": > child-terminated-by-supervisor; exit 0" TERM
                    printf %s "$$" > child-up
                    while :; do sleep .02; done
                ' &
                kid=$!
                : > leader-up
                wait "$kid"
                """#
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let observations = URL(fileURLWithPath: recorder.recordPath).deletingLastPathComponent()
            for (explicitCleanup, pty) in [
                (true, false), (false, false), (true, true), (false, true),
            ] {
                let directory = observations.appendingPathComponent(
                    (explicitCleanup ? "cleanup-actors-" : "signal-actors-") + UUID().uuidString
                )
                try FileManager.default.createDirectory(
                    at: directory,
                    withIntermediateDirectories: true
                )
                let session = try await WendyE2ESession.begin(
                    for: .current,
                    workingDirectory: directory.path,
                    recorder: recorder
                )
                try await session.withProcess(
                    executable: "/bin/sh",
                    arguments: ["-c", script],
                    mode: pty ? .pty(rows: 45, columns: 140) : .pipes,
                    timeoutSeconds: 8,
                    terminationGraceSeconds: 1,
                    recording: .privateCommand
                ) { child in
                    let descendant = try await waitForSignalActors(in: directory)
                    #expect(kill(descendant, 0) == 0)
                    if explicitCleanup {
                        try await child.cleanup()
                    } else {
                        try await child.signal(SIGTERM, deadline: .now.advanced(by: .seconds(2)))
                    }
                    let exit = try await child.wait(deadline: .now.advanced(by: .seconds(3)))
                    #expect(exit.isSuccess && exit.code == 0 && exit.signal == 0)
                    #expect(exit.descendantCleanupRequired == nil)
                    var strictAccepted = false
                    do {
                        try exit.requireCleanForegroundExit()
                        strictAccepted = true
                    } catch {
                        #expect(
                            error as? WendyE2ELiveProcessError
                                == .descendantObservationIndeterminate
                        )
                    }
                    #expect(!strictAccepted)
                    for marker in [
                        "leader-terminated-by-supervisor", "child-terminated-by-supervisor",
                    ] {
                        #expect(
                            FileManager.default.fileExists(
                                atPath: directory.appendingPathComponent(marker).path
                            )
                        )
                    }
                    #expect(kill(exit.pid, 0) == -1 && errno == ESRCH)
                    #expect(kill(descendant, 0) == -1 && errno == ESRCH)
                    let proof: [String: Any] = [
                        "leaderPID": exit.pid, "descendantPID": descendant,
                        "code": exit.code, "signal": exit.signal, "strictAccepted": strictAccepted,
                        "mode": pty ? "pty" : "pipes", "explicitCleanup": explicitCleanup,
                        "descendantCleanupRequired": exit.descendantCleanupRequired.map {
                            String($0)
                        } ?? "indeterminate",
                        "leaderAbsentAfterWait": kill(exit.pid, 0) == -1 && errno == ESRCH,
                        "descendantAbsentAfterWait": kill(descendant, 0) == -1 && errno == ESRCH,
                        "bothSignalsAcknowledged": [
                            "leader-terminated-by-supervisor", "child-terminated-by-supervisor",
                        ].allSatisfy {
                            FileManager.default.fileExists(
                                atPath: directory.appendingPathComponent($0).path
                            )
                        },
                    ]
                    try JSONSerialization.data(
                        withJSONObject: proof,
                        options: [.prettyPrinted, .sortedKeys]
                    )
                    .write(to: directory.appendingPathComponent("intervention-cleanup.json"))
                }
            }
            let log = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            #expect(
                log.contains("exited(0); timedOut=false; descendantCleanupRequired=indeterminate")
            )
        }

        @Test
        func `outside review signal actors cannot claim a natural exit after cleanup`() async throws
        {
            let scratch = FileManager.default.temporaryDirectory.appendingPathComponent(
                "swift-term-actors-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(at: scratch, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: scratch) }
            let compiler = try await WendyE2ESession.begin(for: .current)
            let source = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .appendingPathComponent("Fixtures/TermActors.swift")
            let executable = scratch.appendingPathComponent("term-actors")
            try await compiler.run(
                executable: "swiftc",
                arguments: [source.path, "-o", executable.path],
                timeoutSeconds: 30
            ).requireSuccess()
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let observations = URL(fileURLWithPath: recorder.recordPath).deletingLastPathComponent()
            for pty in [false, true] {
                for leaderFirst in [false, true] {
                    let directory = observations.appendingPathComponent(
                        "swift-actors-" + UUID().uuidString
                    )
                    try FileManager.default.createDirectory(
                        at: directory,
                        withIntermediateDirectories: true
                    )
                    let session = try await WendyE2ESession.begin(
                        for: .current,
                        workingDirectory: directory.path,
                        recorder: recorder
                    )
                    try await session.withProcess(
                        executable: executable.path,
                        arguments: [directory.path],
                        environment: ["PATH": "/usr/bin:/bin"],
                        mode: pty ? .pty(rows: 45, columns: 140) : .pipes,
                        timeoutSeconds: 8,
                        terminationGraceSeconds: 1,
                        recording: .privateCommand
                    ) { child in
                        let descendant = try await waitForSignalActors(in: directory)
                        let leader = await child.pid
                        #expect(leader != descendant && getpgid(descendant) == leader)
                        #expect(kill(descendant, 0) == 0)
                        if leaderFirst {
                            try await child.signal(
                                SIGTERM,
                                deadline: .now.advanced(by: .seconds(2))
                            )
                            try await Task.sleep(for: .milliseconds(100))
                            #expect(kill(leader, 0) == 0 && kill(descendant, 0) == 0)
                            #expect(
                                !FileManager.default.fileExists(
                                    atPath: directory.appendingPathComponent(
                                        "child-terminated-by-supervisor"
                                    ).path
                                )
                            )
                            #expect(
                                !FileManager.default.fileExists(
                                    atPath: directory.appendingPathComponent(
                                        "leader-terminated-by-supervisor"
                                    ).path
                                )
                            )
                        }
                        try await child.cleanup()
                        let exit = try await child.wait(deadline: .now.advanced(by: .seconds(2)))
                        #expect(exit.isSuccess && exit.code == 0 && exit.signal == 0)
                        #expect(
                            exit.descendantCleanupRequired == nil
                                && exit.descendantCleanupRequiredAfterLeaderInterrupt == nil
                        )
                        #expect(throws: WendyE2ELiveProcessError.descendantObservationIndeterminate)
                        { try exit.requireCleanForegroundExit() }
                        for actor in ["leader", "child"] {
                            #expect(
                                FileManager.default.fileExists(
                                    atPath: directory.appendingPathComponent(
                                        actor + "-terminated-by-supervisor"
                                    ).path
                                )
                            )
                        }
                        #expect(kill(leader, 0) == -1 && errno == ESRCH)
                        #expect(kill(descendant, 0) == -1 && errno == ESRCH)
                        let facts = try JSONSerialization.data(
                            withJSONObject: [
                                "swiftTermActors": true, "pty": pty, "leaderFirst": leaderFirst,
                                "leaderPID": leader, "childPID": descendant,
                                "sameOwnedGroup": true, "bothSignalsAcknowledged": true,
                                "code": exit.code, "signal": exit.signal,
                                "strictObservation": "indeterminate", "bothPIDsGone": true,
                            ],
                            options: [.sortedKeys]
                        )
                        try facts.write(to: directory.appendingPathComponent("receipt.json"))
                        print(String(decoding: facts, as: UTF8.self))
                    }
                }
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
