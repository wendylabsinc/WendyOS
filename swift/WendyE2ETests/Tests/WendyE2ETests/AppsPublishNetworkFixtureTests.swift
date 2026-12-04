import Foundation
import Testing
import WendyE2ETesting

#if os(macOS)
    import Darwin

    /// Actual local TCP observation control; no Cloud publish or registry result is claimed.
    @Suite(
        .serialized,
        .enabled(
            if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .macOS
        )
    )
    struct AppsPublishNetworkFixtureTests {
        /** A bounded Swift HTTP receiver stores all real PUT bytes before returning success. */
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_NETWORK_CONTROL_PORT"]
                    != nil,
                "Requires an exclusively reserved loopback port"
            )
        )
        func `observes real owned loopback upload bytes and preserves the actual command exit`()
            async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try #require(
                    Int(
                        ProcessInfo.processInfo.environment[
                            "WENDY_E2E_APPS_NETWORK_CONTROL_PORT"
                        ]
                            ?? ""
                    )
                )
                try #require((1024...65535).contains(port))
                try await cli.sh("true")
                let bytes = 12 * 1_048_576
                try AppsFixtureFiles.withRoot(cli) { files in
                    try files.writeFile(to: "payload", limit: Int64(bytes)) { handle in
                        for _ in 0..<192 {
                            try handle.write(contentsOf: Data(repeating: 0x61, count: 65_536))
                        }
                    }
                }
                let listener = try Self.listener(port: UInt16(port))
                defer { _ = Darwin.close(listener) }
                try await withThrowingTaskGroup(of: Void.self) { group in
                    // Blocking POSIX polling is bounded to 100ms between cancellation checks;
                    // the structured scope joins it before closing the listening descriptor.
                    group.addTask { try Self.receive(cli, listener: listener, bytes: bytes) }
                    do {
                        let observed = try await AppsPublishNetworkFixture.observe(
                            cli,
                            executable: "/usr/bin/curl",
                            arguments: [
                                "--silent", "--show-error", "--fail", "--noproxy", "*",
                                "--connect-timeout", "2", "--max-time", "45", "--limit-rate",
                                "1M",
                                "--header", "Expect:", "--upload-file", "payload",
                                "http://127.0.0.1:\(port)/upload",
                            ],
                            timeoutSeconds: 48
                        )
                        try #require(observed.exit.isSuccess)
                        #expect(observed.stdout == "OK")
                        #expect(observed.stderr.isEmpty)
                        try await group.waitForAll()
                        try await cli.sh("cmp payload received")
                        let timeline = try AppsFixtureFiles.withRoot(cli) {
                            try JSONDecoder().decode(
                                AppsPublishNetworkFixture.Timeline.self,
                                from: $0.read("publish-network.json")
                            )
                        }
                        #expect(timeline.cliPID == observed.exit.pid)
                        #expect(timeline.cliExit == 0 && timeline.timedOut == false)
                        #expect(timeline.observerErrors.isEmpty)
                        let transfer = try #require(
                            timeline.transfers.first { $0.connection.contains("127.0.0.1:\(port)") }
                        )
                        var column: Int?
                        var counts: [UInt64] = []
                        for sample in timeline.samples {
                            if let index = sample.fields.firstIndex(of: "bytes_out") {
                                column = index
                            }
                            if let column, sample.fields.count > column,
                                sample.fields.contains(where: {
                                    $0.trimmingCharacters(in: .whitespaces) == transfer.connection
                                }),
                                let count = UInt64(
                                    sample.fields[column].trimmingCharacters(in: .whitespaces)
                                )
                            {
                                counts.append(count)
                            }
                        }
                        try #require(counts.count >= 6)
                        #expect(
                            zip(counts, counts.dropFirst()).allSatisfy { pair in pair.0 <= pair.1 },
                            "Actual per-connection counters stay cumulative across nettop batches"
                        )
                        #expect(
                            transfer.bulkBytes <= (counts.last ?? 0),
                            "Batch restarts must not double-count transmitted bytes"
                        )

                        print(
                            "Native TCP observation: "
                                + String(
                                    decoding: try JSONEncoder().encode(timeline.transfers),
                                    as: UTF8.self
                                )
                        )
                        #expect(
                            timeline.transfers.contains {
                                $0.bulkSamples >= 2 && $0.activeSeconds >= 6
                                    && $0.bulkBytes >= 2 * 1_048_576
                            }
                        )
                    } catch {
                        group.cancelAll()
                        throw error
                    }
                }
                try await cli.sh("rm payload received publish-network.json")
            }
        }

        /** The normal CLI still runs through its real isolated session without a saved account. */
        @Test
        func `retains a real publish help invocation through the native observer`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("true")
                let observed = try await AppsPublishNetworkFixture.observe(
                    cli,
                    executable: "wendy",
                    arguments: [
                        "app", "publish", "--help", "--tag", "1.0.0", "--oci-layout",
                        "missing-control-layout", "--platform", "linux/arm64", "--cloud-grpc",
                        "127.0.0.1:1",
                    ],
                    timeoutSeconds: 10
                )
                #expect(observed.exit.isSuccess)
                #expect(!observed.stdout.isEmpty)
                #expect(observed.stderr.isEmpty)
            }
        }

        /** Ordinary exits 23 and 124 remain distinct from a native deadline; both streams are real. */
        @Test
        func `retains ordinary nonzero exits and separate streams without relabeling a timeout`()
            async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("true")
                for code in [23, 124] {
                    let observed = try await AppsPublishNetworkFixture.observe(
                        cli,
                        executable: "/bin/sh",
                        arguments: [
                            "-c",
                            "printf 'command stdout\\n'; printf 'command stderr\\n' >&2; exit \(code)",
                        ],
                        timeoutSeconds: 5
                    )
                    #expect(observed.exit.code == Int32(code) && observed.exit.signal == 0)
                    #expect(!observed.exit.timedOut)
                    #expect(observed.stdout == "command stdout\n")
                    #expect(observed.stderr == "command stderr\n")
                    let timeline = try AppsFixtureFiles.withRoot(cli) {
                        try JSONDecoder().decode(
                            AppsPublishNetworkFixture.Timeline.self,
                            from: $0.read("publish-network.json")
                        )
                    }
                    #expect(timeline.cliExit == Int32(code) && timeline.timedOut == false)
                }
            }
        }

        /** Real FIFO blocking is killed by the native publisher deadline; another owned group survives. */
        @Test
        func `retains partial streams and a true deadline while leaving an unrelated group alive`()
            async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("mkfifo blocked")
                try await cli.withProcess(
                    executable: "/bin/sleep",
                    arguments: ["30"],
                    timeoutSeconds: 30
                ) { unrelated in
                    let begin = ContinuousClock.now
                    let observed = try await AppsPublishNetworkFixture.observe(
                        cli,
                        executable: "/bin/sh",
                        arguments: [
                            "-c",
                            "printf 'before read\\n'; printf 'before error\\n' >&2; sh -c 'echo $$ > child.pid; cat blocked'",
                        ],
                        timeoutSeconds: 1
                    )
                    #expect(observed.exit.timedOut)
                    #expect(observed.stdout == "before read\n")
                    #expect(
                        observed.stderr == "before error\nE2E command timed out after 1 seconds\n"
                    )
                    #expect(begin.duration(to: .now) < .seconds(12))
                    let child = try AppsFixtureFiles.withRoot(cli) {
                        try String(decoding: $0.read("child.pid"), as: UTF8.self)
                            .trimmingCharacters(in: .whitespacesAndNewlines)
                    }
                    try #require(Int32(child) != nil)
                    for pid in [String(observed.exit.pid), child] {
                        let gone = try await cli.run(
                            executable: "/bin/kill",
                            arguments: ["-0", pid],
                            timeoutSeconds: 1
                        )
                        #expect(gone.status.isFailure)
                    }
                    let alive = try await cli.run(
                        executable: "/bin/kill",
                        arguments: ["-0", String(await unrelated.pid)],
                        timeoutSeconds: 1
                    )
                    #expect(alive.status.isSuccess)
                    let timeline = try AppsFixtureFiles.withRoot(cli) {
                        try JSONDecoder().decode(
                            AppsPublishNetworkFixture.Timeline.self,
                            from: $0.read("publish-network.json")
                        )
                    }
                    #expect(timeline.cliExit == 124 && timeline.timedOut == true)
                }
                try await cli.sh("rm blocked child.pid publish-network.json")
            }
        }

        /** A declared unavailable observer is a fixture error; the ordinary command still finishes with its own status. */
        @Test
        func `reports an observer failure without changing the commands completion or exit`()
            async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("true")
                let observed = try await AppsPublishNetworkFixture.observe(
                    cli,
                    executable: "/bin/sh",
                    arguments: [
                        "-c",
                        "printf 'begun\\n'; sleep 1; printf 'finished\\n'; printf 'kept stderr\\n' >&2; exit 23",
                    ],
                    timeoutSeconds: 5,
                    observerExecutable: "/usr/bin/false"
                )
                #expect(observed.exit.code == 23 && !observed.exit.timedOut)
                #expect(observed.stdout == "begun\nfinished\n")
                #expect(observed.stderr == "kept stderr\n")
                let timeline = try AppsFixtureFiles.withRoot(cli) {
                    try JSONDecoder().decode(
                        AppsPublishNetworkFixture.Timeline.self,
                        from: $0.read("publish-network.json")
                    )
                }
                #expect(timeline.cliExit == 23 && timeline.timedOut == false)
                #expect(!timeline.observerErrors.isEmpty)
                #expect(timeline.transfers.isEmpty)
            }
        }

        /** The former foreground wrapper closed stdin; native observation preserves that scripted boundary. */
        @Test
        func `supplies stdin EOF to a noninteractive command`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("true")
                let observed = try await AppsPublishNetworkFixture.observe(
                    cli,
                    executable: "/bin/sh",
                    arguments: [
                        "-c", "if read unexpected; then exit 23; fi; printf 'stdin closed\\n'",
                    ],
                    timeoutSeconds: 2
                )
                #expect(observed.exit.isSuccess)
                #expect(!observed.exit.timedOut)
                #expect(observed.stdout == "stdin closed\n")
                #expect(observed.stderr.isEmpty)
            }
        }

        /** Header columns, quoting, midnight rollover and sparse/refused samples keep their original meaning. */
        @Test
        func
            `decodes CSV clocks and real counter deltas without inferring an upload from elapsed time`()
            throws
        {
            let csv =
                "time,name,bytes_out\n23:59:59.000,\"tcp6 local,remote\",1048576\n00:00:01.000,\"tcp6 local,remote\",2097152\n"
            let rows = try AppsPublishNetworkFixture.parseCSV(csv)
            let measured = AppsPublishNetworkFixture.measure(rows)
            #expect(measured.transfers.count == 1)
            #expect(measured.transfers.first?.activeSeconds == 2)
            #expect(measured.transfers.first?.bulkBytes == 2_097_152)
            #expect(measured.transfers.first?.bulkSamples == 2)
            #expect(
                AppsPublishNetworkFixture.measure([["time", "bytes_out"], ["00:00:00.000", "0"]])
                    .transfers.isEmpty
            )
            #expect(throws: AppsPublishNetworkFixture.Failure.invalidCSV) {
                try AppsPublishNetworkFixture.parseCSV("\"unterminated")
            }
        }

        private enum ReceiverFailure: Error { case socket, timeout, request, closed }

        private static func listener(port: UInt16) throws -> Int32 {
            let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
            guard fd >= 0 else { throw ReceiverFailure.socket }
            do {
                var one: Int32 = 1
                guard
                    setsockopt(
                        fd,
                        SOL_SOCKET,
                        SO_REUSEADDR,
                        &one,
                        socklen_t(MemoryLayout<Int32>.size)
                    ) == 0,
                    fcntl(fd, F_SETFD, FD_CLOEXEC) == 0,
                    fcntl(fd, F_SETFL, O_NONBLOCK) == 0
                else { throw ReceiverFailure.socket }
                var address = sockaddr_in()
                address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
                address.sin_family = sa_family_t(AF_INET)
                address.sin_port = port.bigEndian
                address.sin_addr = in_addr(s_addr: inet_addr("127.0.0.1"))
                let result = withUnsafePointer(to: &address) {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        Darwin.bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
                guard result == 0, Darwin.listen(fd, 1) == 0 else {
                    throw ReceiverFailure.socket
                }
                return fd
            } catch {
                _ = Darwin.close(fd)
                throw error
            }
        }

        private static func ready(
            _ fd: Int32,
            event: Int16,
            deadline: ContinuousClock.Instant
        ) throws {
            while true {
                try Task.checkCancellation()
                guard ContinuousClock.now < deadline else { throw ReceiverFailure.timeout }
                var item = pollfd(fd: fd, events: event, revents: 0)
                let result = Darwin.poll(&item, 1, 100)
                if result > 0 { return }
                if result < 0 && errno != EINTR { throw ReceiverFailure.socket }
            }
        }

        private static func receive(_ cli: WendyE2ESession, listener: Int32, bytes: Int) throws {
            let deadline = ContinuousClock.now.advanced(by: .seconds(50))
            try ready(listener, event: Int16(POLLIN), deadline: deadline)
            let peer = Darwin.accept(listener, nil, nil)
            guard peer >= 0 else { throw ReceiverFailure.socket }
            defer { _ = Darwin.close(peer) }
            var one: Int32 = 1
            guard fcntl(peer, F_SETFD, FD_CLOEXEC) == 0, fcntl(peer, F_SETFL, O_NONBLOCK) == 0,
                setsockopt(
                    peer,
                    SOL_SOCKET,
                    SO_NOSIGPIPE,
                    &one,
                    socklen_t(MemoryLayout<Int32>.size)
                ) == 0
            else { throw ReceiverFailure.socket }
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.writeFile(to: "received", limit: Int64(bytes)) { file in
                    var header = Data()
                    var body = false
                    var received = 0
                    var buffer = [UInt8](repeating: 0, count: 65_536)
                    while received < bytes {
                        try ready(peer, event: Int16(POLLIN), deadline: deadline)
                        let count = Darwin.recv(peer, &buffer, buffer.count, 0)
                        if count < 0 && (errno == EAGAIN || errno == EINTR) { continue }
                        guard count > 0 else { throw ReceiverFailure.closed }
                        var data = Data(buffer.prefix(count))
                        if !body {
                            header.append(data)
                            if let end = header.range(of: Data("\r\n\r\n".utf8)) {
                                let text = String(
                                    decoding: header[..<end.lowerBound],
                                    as: UTF8.self
                                ).lowercased()
                                guard text.hasPrefix("put /upload http/1.1\r\n"),
                                    text.components(separatedBy: "\r\n").contains(
                                        "content-length: \(bytes)"
                                    ),
                                    end.upperBound <= 8192
                                else { throw ReceiverFailure.request }
                                data = Data(header[end.upperBound...])
                                header.removeAll()
                                body = true
                            } else {
                                guard header.count <= 8192 else {
                                    throw ReceiverFailure.request
                                }
                                continue
                            }
                        }
                        guard data.count <= bytes - received else {
                            throw ReceiverFailure.request
                        }
                        try file.write(contentsOf: data)
                        received += data.count
                    }
                }
            }
            let response = Array(
                "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK".utf8
            )
            var sent = 0
            while sent < response.count {
                try ready(peer, event: Int16(POLLOUT), deadline: deadline)
                let count = response.withUnsafeBytes {
                    Darwin.send(
                        peer,
                        $0.baseAddress!.advanced(by: sent),
                        response.count - sent,
                        0
                    )
                }
                if count < 0 && (errno == EAGAIN || errno == EINTR) { continue }
                guard count > 0 else { throw ReceiverFailure.closed }
                sent += count
            }
        }
    }

#endif
