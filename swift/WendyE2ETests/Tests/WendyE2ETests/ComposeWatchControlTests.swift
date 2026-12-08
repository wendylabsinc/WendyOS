#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    @Suite
    struct ComposeWatchControlTests {
        private var cycle: String { ComposeWatch.change + "\n" + ComposeWatch.success + "11ms\n" }
        private let cancel = "✗ deploy failed: context canceled (still watching)\n"
        private let rpcCancel =
            "✗ deploy failed: rpc error: code = Canceled desc = context canceled (still watching)\n"
        private let stopped = "Stopping watch.\n"

        @Test func signalBoundaryUsesWholeByteLines() throws {
            let twice = cycle + cycle
            func check(_ before: String, _ inFlight: String, _ after: String) throws {
                let text = before + inFlight + after
                try ComposeWatch.validate(
                    Array(text.utf8),
                    beforeSignal: before.utf8.count,
                    afterSignal: (before + inFlight).utf8.count
                )
            }
            try check(twice, "", stopped)
            try check(twice, stopped, cancel)
            try check(twice, "", stopped + rpcCancel)
            try check(twice.replacingOccurrences(of: "\n", with: "\r\n"), "", stopped)
            try check(twice.replacingOccurrences(of: "\n", with: "\r"), "", stopped)
            for (before, inFlight, after) in [
                (twice + cancel, "", stopped), (twice + stopped, "", ""), (twice, "", cancel),
                (twice, stopped + "✗", String(cancel.dropFirst())),
                (twice, stopped, cancel + cancel),
                (twice, "", stopped + "✗ deploy failed: build error (still watching)\n"),
                (twice + cycle, "", stopped), (twice, "", stopped + cycle), (cycle, "", stopped),
                (twice, "", stopped + "watch error: filesystem failure\n"),
                (twice + "✗", "", String(cancel.dropFirst())),
            ] {
                #expect(throws: AppTerminalError.self) { try check(before, inFlight, after) }
            }
        }

        @Test func serviceEditPreservesPayloadAndSibling() throws {
            let root = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: root) }
            let project = root.appendingPathComponent("project")
            try FileManager.default.createDirectory(at: project, withIntermediateDirectories: false)
            let path = project.appendingPathComponent("compose.yml")
            let source: [String: Any] = [
                "services": [
                    "web": [
                        "image": HTTPAppFixture.prebuiltImage,
                        "command": ["python3", "-c", "print('hello')"],
                    ]
                ]
            ]
            let data = try JSONSerialization.data(withJSONObject: source)
            let first = try ComposeWatch.pair(
                data,
                webPort: 10101,
                siblingPort: 10102,
                edited: false
            )
            let second = try ComposeWatch.pair(
                data,
                webPort: 10101,
                siblingPort: 10102,
                edited: true
            )
            try first.write(to: path)
            try ComposeWatch.replace(path, with: second, original: first)
            #expect(try Data(contentsOf: path) == second)
            #expect(throws: AppTerminalError.self) {
                try ComposeWatch.replace(path, with: second, original: first)
            }
            func roles(_ bytes: Data) throws -> [String: [String: Any]] {
                let doc = try JSONSerialization.jsonObject(with: bytes) as? [String: Any]
                return try #require(doc?["services"] as? [String: [String: Any]])
            }
            let old = try roles(first)
            let changed = try roles(second)
            for role in ["web", "sibling"] {
                #expect(
                    old[role]?["image"] as? String == HTTPAppFixture.prebuiltImage
                        && changed[role]?["image"] as? String == HTTPAppFixture.prebuiltImage
                )
                #expect(
                    changed[role]?["command"] as? [String] == ["python3", "-c", "print('hello')"]
                )
                let original = try #require(old[role]?["environment"] as? [String: String])
                let updated = try #require(changed[role]?["environment"] as? [String: String])
                if role == "web" {
                    #expect(original == ["E2E_HTTP_VERSION": "1.0.0", "E2E_HTTP_PORT": "10101"])
                    #expect(updated == ["E2E_HTTP_VERSION": "2.0.0", "E2E_HTTP_PORT": "10101"])
                } else {
                    #expect(
                        original == ["E2E_HTTP_VERSION": "sibling-v1", "E2E_HTTP_PORT": "10102"]
                            && updated == original
                    )
                }
            }
        }

        @Test(arguments: ["clean", "canceled", "noAck", "failure", "late", "thirdCycle"])
        func realInterruptDrainsOwnedDescendant(_ mode: String) async throws {
            let session = try await WendyE2ESession.begin(for: .current)
            let dir = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: dir) }
            let script = """
                interrupt() {
                    if [ "$2" != noAck ]; then echo "Stopping watch."; fi
                    while [ ! -f "$1/after" ]; do sleep .02; done
                    case "$2" in
                        noAck|canceled) echo '✗ deploy failed: context canceled (still watching)' >&2 ;;
                        failure) echo '✗ deploy failed: image unavailable (still watching)' >&2 ;;
                    esac
                    exit 0
                }
                trap 'interrupt "$1" "$2"' INT
                (trap '' TERM INT; exec sleep 60) &
                echo "$!" > "$1/child"
                cycle() { echo '↻ change detected — redeploying...'; echo '✓ redeployed in 1ms'; }
                cycle; cycle
                while [ ! -f "$1/snapshot" ]; do sleep .02; done
                case "$2" in
                    late) echo '✗ deploy failed: late failure (still watching)' >&2 ;;
                    thirdCycle) cycle ;;
                esac
                touch "$1/observed"
                while :; do sleep .02; done
                """
            let child = try await session.withProcess(
                executable: "/bin/sh",
                arguments: [
                    "-c", #"exec "$@" 2>&1"#, "combine", "/bin/sh", "-c", script, "watch", dir.path,
                    mode,
                ],
                timeoutSeconds: 8
            ) { watcher in
                try await ComposeWatch.waitForCycle(watcher, cycle: 2)
                let pid = try #require(
                    Int32(
                        String(contentsOf: dir.appendingPathComponent("child"), encoding: .utf8)
                            .trimmingCharacters(in: .newlines)
                    )
                )
                try Data().write(to: dir.appendingPathComponent("snapshot"))
                let deadline = ContinuousClock.now.advanced(by: .seconds(2))
                while !FileManager.default.fileExists(
                    atPath: dir.appendingPathComponent("observed").path
                ) {
                    try #require(ContinuousClock.now < deadline)
                    try await Task.sleep(for: .milliseconds(10))
                }
                let sent = try await ComposeWatch.Interrupt.send(to: watcher)
                try Data().write(to: dir.appendingPathComponent("after"))
                if ["clean", "canceled"].contains(mode) {
                    try await sent.requireStopped(watcher)
                } else {
                    await #expect(throws: AppTerminalError.self) {
                        try await sent.requireStopped(watcher)
                    }
                }
                return pid
            }
            #expect(kill(child, 0) == -1 && errno == ESRCH)
        }

        @Test func failedOrPrematureWatcherIsReaped() async throws {
            let session = try await WendyE2ESession.begin(for: .current)
            for program in [
                "exit 0", "printf '%s\\n' '✗ deploy failed: controlled failure'; exec sleep 60",
            ] {
                await #expect(throws: AppTerminalError.self) {
                    try await session.withProcess(
                        executable: "/bin/sh",
                        arguments: ["-c", program],
                        timeoutSeconds: 5
                    ) { process in
                        try await ComposeWatch.waitForCycle(process, cycle: 1)
                    }
                }
            }
        }
    }
#endif
