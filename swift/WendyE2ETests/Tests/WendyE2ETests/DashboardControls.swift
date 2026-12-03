#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    @Suite("Dashboard observer controls")
    struct DashboardControls {
        @Test func metricsAndPeerIsolation() throws {
            let good = [
                "12:30:01 container.cpu.usage │", "0.012 s │",
                "12:30:01 container.memory.usage │", "4096 By │",
            ]
            #expect(DashboardView.metrics(good))
            for bad in [
                ["METRICS │", "Waiting for metrics... │"], Array(good.prefix(2)),
                Array(good.suffix(2)), good + good,
            ] {
                #expect(!DashboardView.metrics(bad))
            }
            for (index, invalid) in [
                (1, "inf s"), (1, "-1 s"), (1, "3 By"), (3, "0 By"), (3, "4 s"),
            ] {
                var bad = good
                bad[index] = invalid + " │"
                #expect(!DashboardView.metrics(bad))
            }
            try DashboardView.checkPeer(
                ["peer RUNNING │ target log"],
                name: "peer",
                instance: "peer-instance"
            )
            for marker in ["peer", "peer-instance"] {
                #expect(throws: DashboardFailure.self) {
                    try DashboardView.checkPeer(
                        ["target │ " + marker],
                        name: "peer",
                        instance: "peer-instance"
                    )
                }
            }
            #expect(throws: DashboardFailure.self) {
                try DashboardView.checkList([" Poll notice: bad"])
            }
        }

        @Test func exactAppRowsAndSelection() {
            let a = "e2e-11111111-1234-1234-1234-123456789012"
            let b = "e2e-22222222-1234-1234-1234-123456789012"
            let first = "> ● \(a.prefix(29))… 1.0"
            let second = "  ○ \(b.prefix(29))… 1.0"
            let summary = "2 apps  ● 1 running  ○ 1 stopped"
            let good = [first, second, summary]
            #expect(
                DashboardView.rows(good, target: a, peer: b) == [
                    .init(name: a, selected: true, running: true),
                    .init(name: b, selected: false, running: false),
                ]
            )
            #expect(DashboardView.removalPrompts(good + ["Remove \(a)? [y/N]"]) == [a])
            for prompt in [
                "Remove \(b)? [y/N]", "Remove \(a.prefix(29))…? [y/N]",
                "Remove \(a)? [y/N] Remove \(b)? [y/N]",
            ] {
                #expect(DashboardView.removalPrompts(good + [prompt]) != [a])
            }
            #expect(DashboardView.removalPrompts(good).isEmpty)
            for rows in [
                [first, second], [first, summary], [first, first, summary],
                [first, "> " + second, summary],
                [first, second, "3 apps  ● 1 running  ○ 1 stopped"],
                [first, second, "2 apps  ● 2 running  ○ 0 stopped"],
                good + ["  ● wendy-ros2-system-cli 1.0"],
            ] {
                #expect(DashboardView.rows(rows, target: a, peer: b).isEmpty)
            }
            #expect(
                DashboardView.rows(good, target: a, peer: String(a.prefix(30)) + "1234").isEmpty
            )
        }

        @Test func taskInventoryAndInspectorIdentity() throws {
            let header = "TASK PID STATUS\n"
            let apps: Set<String> = ["target", "peer_web"]
            let base = header + "target 10 RUNNING\npeer_web 20 RUNNING\n"
            #expect(
                try DashboardRuntime.parseTasks(base, expected: apps) == [
                    "target": 10, "peer_web": 20,
                ]
            )
            for bad in [
                base + "foreign 12 RUNNING", base + "target 12 RUNNING",
                base + "\(DashboardRuntime.inspector) 10 RUNNING",
                base.replacingOccurrences(of: "RUNNING", with: "STOPPED"),
                header + "peer_web 20 RUNNING",
            ] {
                #expect(throws: DashboardFailure.self) {
                    try DashboardRuntime.parseTasks(bad, expected: apps)
                }
            }
            let id = DashboardRuntime.inspector
            let version = DashboardRuntime.digest
            let valid = """
                {"ID":"\(id)","SnapshotKey":"\(id)","Snapshotter":"overlayfs","CreatedAt":"creation",
                 "Image":"ghcr.io/wendylabsinc/wendy-ros2-inspector@\(version)","Spec":{"process":{"args":["sleep","infinity"]}},
                 "Labels":{"sh.wendy/ros2.system-cli":"humble","sh.wendy/ros2.rmw":"rmw_fastrtps_cpp","sh.wendy/ros2.inspector.version":"\(version)"}}
                """
            #expect(try DashboardRuntime.inspectorIdentity(valid) == "creation")
            for (value, bad) in [
                ("\"ID\":\"\(id)\"", "\"ID\":\"other\""),
                ("\"SnapshotKey\":\"\(id)\"", "\"SnapshotKey\":\"other\""),
                ("overlayfs", "other"), ("creation", ""), ("ghcr.io/", "other/"),
                ("infinity", "other"),
                ("humble", "other"), ("rmw_fastrtps_cpp", "other"), ("inspector.version", "other"),
                ("\"Labels\":{", "\"Labels\":{\"sh.wendy/app.id\":\"x\","),
            ] {
                #expect(throws: DashboardFailure.self) {
                    try DashboardRuntime.inspectorIdentity(
                        valid.replacingOccurrences(of: value, with: bad)
                    )
                }
            }
            let original = DashboardRuntime.Tasks(
                pids: ["target": 10, "peer_web": 20, id: 30],
                inspectorCreated: "creation"
            )
            let remaining = original.removing("target")
            for changed in [
                DashboardRuntime.Tasks(
                    pids: ["peer_web": 21, id: 30],
                    inspectorCreated: "creation"
                ),
                .init(pids: ["peer_web": 20, id: 31], inspectorCreated: "creation"),
                .init(pids: remaining.pids, inspectorCreated: "replacement"),
            ] {
                #expect(remaining != changed)
            }
        }

        @Test func readinessRequiresHTTP200() throws {
            let body =
                #"{"app":"target","version":"1.0.0","requests":1,"instance":"00000000-0000-4000-8000-000000000001","burstBytesPerStream":0}"#
            #expect(try DashboardRuntime.readyResponse(body + "\n200", for: "target").requests == 1)
            for status in ["201", "302", "503", "", "2000"] {
                #expect(throws: DashboardFailure.self) {
                    try DashboardRuntime.readyResponse(body + "\n" + status, for: "target")
                }
            }
        }

        @Test func restartsRetryOnlyLoopbackConnectionRefusal() {
            let refusal = "* connect to 127.0.0.1 port 43111 failed: Connection refused"
            #expect(
                DashboardRuntime.connectionRefused(
                    exit: 7,
                    output: "\n000",
                    diagnostic: refusal,
                    port: 43111
                )
            )
            for (code, response, error) in [
                (0, "\n503", ""), (0, "\n500", refusal), (28, "\n000", "Connection timed out"),
                (7, "\n000", "* connect to 127.0.0.1 port 43112 failed: Connection refused"),
                (7, "\n000", "* connect to 127.0.0.1 port 43111 failed: No route to host"),
            ] {
                #expect(
                    !DashboardRuntime.connectionRefused(
                        exit: code,
                        output: response,
                        diagnostic: error,
                        port: 43111
                    )
                )
            }
        }

        @Test func partialDismissalCannotAuthorizeAnAction() async throws {
            let app = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector,
                mode: .sourceBuild,
                managedPort: 18001
            )
            let peer = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector,
                mode: .prebuiltCompose,
                managedPort: 18002
            )
            try await WendyE2ESession.with(.current) { cli in
                let runtime = DashboardRuntime(
                    cli: cli,
                    app: app,
                    peer: peer,
                    instance: "target",
                    peerInstance: "peer"
                )
                let script = #"""
                    set -eu
                    original=$(stty -g); stty raw -echo
                    esc=$(printf '\033')
                    rows() {
                      printf '\033[H%s ● %s 1.0\033[K\r\n%s ● %s 1.0\033[K\r\n2 apps  ● 2 running  ○ 0 stopped\033[K' "$1" "$target" "$2" "$peer"
                    }
                    key() { dd bs=1 count="$1" 2>/dev/null; }
                    target=$1; peer=$2
                    rows '>' ' '
                    test "$(key 1)" = r
                    printf '\033[4;1H  Remove %s? [y/N]' "$target"
                    test "$(key 1)" = n
                    printf '\033[4;1H\033[K  Remove %s? [y/' "$target"
                    stty min 0 time 2
                    test -z "$(key 1)" || exit 71
                    printf 'N]'
                    test -z "$(key 1)" || exit 72
                    stty min 1 time 0
                    printf '\033[4;1H\033[K'
                    test "$(key 3)" = "${esc}[B"; rows ' ' '>'
                    test "$(key 3)" = "${esc}[A"; rows '>' ' '
                    test "$(key 1)" = x
                    printf '\033[5;1Haction accepted'
                    test "$(key 1)" = q; stty "$original"
                    """#
                try await cli.withProcess(
                    executable: "/bin/sh",
                    arguments: ["-c", script, "control", app.app, peer.app],
                    mode: .pty(rows: 22, columns: 360),
                    timeoutSeconds: 10
                ) { child in
                    let terminal = try DashboardTerminal(
                        child,
                        forbidden: [],
                        check: DashboardView.checkList
                    )
                    try await runtime.operate(terminal, running: true, key: "x")
                    try await terminal.waitFor("action after completed dismissal") {
                        $0.contains { $0.contains("action accepted") }
                    }
                    try await terminal.quit()
                }
            }
        }

        /// The kernel PTY can deliver the final forbidden bytes after the CLI has
        /// already exited. Save the original tail and reject it even if erased.
        @Test func realTerminalTailExitAndCleanup() async throws {
            let dir = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: dir) }
            let session = try await WendyE2ESession.begin(for: .current, workingDirectory: dir.path)
            do {
                for mode in [
                    "success", "late-peer", "late-list", "erased-list", "leaking-child", "bad-exit",
                    "raw",
                    "missing",
                ] {
                    let file = dir.appendingPathComponent(mode + ".pty")
                    let script = """
                        initial=$(stty -g) || exit 5
                        stty raw -echo || exit 5
                        printf '\\033[2J\\033[Hready'
                        key=$(dd bs=1 count=1 2>/dev/null)
                        test "$key" = q || exit 7
                        if test "$1" = late-peer; then printf 'app=forbidden-peer\\033[2J\\033[Hclean'; fi
                        if test "$1" = late-list; then printf '\\033[2J\\033[HError: late failure'; fi
                        if test "$1" = erased-list; then
                          printf '\\033[?1049h\\033[HError: late failure'
                          sleep 0.15; printf '\\033[?1049l'
                        fi
                        if test "$1" = leaking-child; then
                          (trap '' HUP; exec sleep 15) </dev/null >/dev/null 2>&1 &
                          leak=$!; sleep 0.15; kill -0 "$leak" || exit 8
                        fi
                        if test "$1" != raw; then stty "$initial"; fi
                        test "$1" != bad-exit
                        """
                    let child = try await session.startProcess(
                        executable: "/bin/sh",
                        arguments: ["-c", script, "control", mode],
                        mode: .pty(rows: 22, columns: 360),
                        timeoutSeconds: 6
                    )
                    let terminal = try DashboardTerminal(
                        child,
                        forbidden: ["app=forbidden-peer"],
                        check: DashboardView.checkList
                    )
                    var failure: DashboardFailure?
                    var neededDescendantCleanup = false
                    do {
                        try await terminal.waitFor("startup", seconds: 1) { lines in
                            lines[0].hasPrefix(mode == "missing" ? "unreachable" : "ready")
                        }
                        try await terminal.quit()
                    } catch WendyE2ELiveProcessError.descendantCleanupRequired {
                        neededDescendantCleanup = true
                    } catch let error as DashboardFailure { failure = error } catch {
                        try await child.cleanup()
                        throw error
                    }
                    try await child.cleanup()
                    do { try await terminal.save(file) } catch let error as DashboardFailure {
                        failure = error
                    }
                    #expect(neededDescendantCleanup == (mode == "leaking-child"))
                    switch mode {
                    case "success", "leaking-child": #expect(failure == nil)
                    case "late-peer":
                        #expect(failure?.description.contains("Peer log") == true)
                        let data = try Data(contentsOf: file)
                        #expect(
                            data.range(of: Data("app=forbidden-peer\u{1b}[2J\u{1b}[Hclean".utf8))
                                != nil
                        )
                    case "late-list", "erased-list":
                        #expect(
                            failure?.description.contains("App list reported a diagnostic") == true
                        )
                    case "raw": #expect(failure?.description.contains("restore terminal") == true)
                    case "bad-exit": #expect(failure?.description.contains("q exited") == true)
                    default: #expect(failure?.description.contains("Timed out") == true)
                    }
                    let pid = await child.pid
                    #expect(pid > 1)
                    #expect(kill(-pid, 0) == -1 && errno == ESRCH)
                }
            } catch {
                try await session.end()
                throw error
            }
            try await session.end()
        }
    }
#endif
