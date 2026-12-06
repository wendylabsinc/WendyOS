#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    @testable import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite(.serialized) struct WendyE2EGroupInterruptTests {
        private func receive(
            _ process: WendyE2ELiveProcess,
            until markers: [String],
            bytes: inout [UInt8]
        ) async throws {
            let deadline = ContinuousClock.now.advanced(by: .seconds(3))
            func complete() -> Bool {
                let lines = bytes.split(separator: 10, omittingEmptySubsequences: false)
                    .dropLast().map { String(decoding: $0, as: UTF8.self) }
                return markers.allSatisfy { marker in lines.contains { $0.contains(marker) } }
            }
            while !complete() {
                bytes += try #require(await process.readStdout(deadline: deadline))
            }
        }

        @Test
        func
            `group interrupt reaches leader and child while leader signal and sibling stay separate`()
            async throws
        {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                "group-interrupt-" + UUID().uuidString
            )
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: root) }
            let session = try await WendyE2ESession.begin(for: .current)
            let source = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .appendingPathComponent("Fixtures/GroupInterruptChild.swift")
            let executable = root.appendingPathComponent("child").path
            try await session.run(
                executable: "swiftc",
                arguments: [source.path, "-o", executable],
                timeoutSeconds: 30
            ).requireSuccess()
            for pty in [false, true] {
                for group in [false, true] {
                    try await session.withProcess(executable: "/bin/cat", timeoutSeconds: 10) {
                        sibling in
                        try await session.withProcess(
                            executable: executable,
                            mode: pty ? .pty(rows: 48, columns: 128) : .pipes,
                            timeoutSeconds: 8
                        ) { process in
                            var bytes: [UInt8] = []
                            try await receive(
                                process,
                                until: ["leader-ready", "child-ready"],
                                bytes: &bytes
                            )
                            let text = String(decoding: bytes, as: UTF8.self)
                            let lines = text.split(whereSeparator: \.isNewline).map {
                                $0.split(separator: " ")
                            }
                            let childLine = try #require(lines.first { $0.first == "child-ready" })
                            try #require(childLine.count == 3)
                            let childPID = try #require(Int32(childLine[1]))
                            let leaderPID = await process.pid
                            #expect(Int32(childLine[2]) == leaderPID)
                            #expect(kill(childPID, 0) == 0)
                            if group {
                                try await process.interruptGroup(
                                    deadline: .now.advanced(by: .seconds(2))
                                )
                            } else {
                                try await process.signal(
                                    SIGINT,
                                    deadline: .now.advanced(by: .seconds(2))
                                )
                            }
                            try await receive(
                                process,
                                until: group ? ["leader-INT", "child-INT"] : ["leader-INT"],
                                bytes: &bytes
                            )
                            if !group {
                                bytes += try await process.consumeReadyStdout()
                                #expect(
                                    !String(decoding: bytes, as: UTF8.self).contains("child-INT")
                                )
                            }
                            let siblingPID = await sibling.pid
                            #expect(kill(siblingPID, 0) == 0)
                            try await sibling.write(
                                Array("survived\n".utf8),
                                deadline: .now.advanced(by: .seconds(1))
                            )
                            var siblingBytes: [UInt8] = []
                            try await receive(sibling, until: ["survived"], bytes: &siblingBytes)
                            try await process.write(
                                Array("release\n".utf8),
                                deadline: .now.advanced(by: .seconds(1))
                            )
                            while let next = try await process.readStdout(
                                deadline: .now.advanced(by: .seconds(3))
                            ) { bytes += next }
                            let exit = try await process.wait(
                                deadline: .now.advanced(by: .seconds(2))
                            )
                            #expect(
                                exit.isSuccess
                                    && String(decoding: bytes, as: UTF8.self).contains(
                                        "child-exit 0"
                                    )
                            )
                            #expect(exit.descendantCleanupRequired == nil)
                            #expect(
                                exit.descendantCleanupRequiredAfterLeaderInterrupt
                                    == (group ? nil : false)
                            )
                            #expect(kill(leaderPID, 0) == -1 && errno == ESRCH)
                            #expect(kill(childPID, 0) == -1 && errno == ESRCH)
                            await #expect(throws: WendyE2ELiveProcessError.alreadyExited) {
                                try await process.interruptGroup(
                                    deadline: .now.advanced(by: .seconds(1))
                                )
                            }
                            await #expect(
                                throws: WendyE2ELiveProcessError.deadlineExceeded(
                                    operation: "signal"
                                )
                            ) {
                                try await sibling.interruptGroup(
                                    deadline: .now.advanced(by: .seconds(-1))
                                )
                            }
                            try await sibling.closeStdin()
                            #expect(
                                try await sibling.wait(deadline: .now.advanced(by: .seconds(2)))
                                    .isSuccess
                            )
                            let facts = try JSONSerialization.data(
                                withJSONObject: [
                                    "groupInterrupt": group, "pty": pty,
                                    "leaderPID": leaderPID, "childPID": childPID,
                                    "siblingPID": siblingPID, "siblingSurvived": true,
                                    "code": exit.code, "signal": exit.signal,
                                    "transcript": String(decoding: bytes, as: UTF8.self),
                                    "leaderAndChildReaped": true,
                                ],
                                options: [.sortedKeys]
                            )
                            print(String(decoding: facts, as: UTF8.self))
                        }
                    }
                }
            }
        }
    }
#endif
