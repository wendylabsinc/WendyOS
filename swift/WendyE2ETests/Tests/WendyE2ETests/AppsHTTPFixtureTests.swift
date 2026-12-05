import Foundation
import Testing
import WendyE2ETesting

#if os(macOS)
    import Darwin

    /// Local transport controls only; no Cloud identity or physical target.
    @Suite(
        .serialized,
        .enabled(
            if: WendyE2EMachine.cli.isLocal
                && ProcessInfo.processInfo.environment["WENDY_E2E_APPS_HTTP_CONTROL_PORT"] != nil,
            "Requires an exclusively reserved local HTTP port"
        )
    )
    struct AppsHTTPFixtureTests {
        /** The real sample independently supplies baked version/configuration; argv and prior shell reads agree. */
        @Test
        func `reads the real sample response with session environment and legacy parity`()
            async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
                try AppsBuilderFixture.copySmallSource(cli)
                let built = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: [
                        "-u", "GOOS", "-u", "GOARCH", "CGO_ENABLED=0", "GOPROXY=off",
                        "GOSUMDB=off", "GOTOOLCHAIN=local", "go", "build", "-trimpath",
                        "-buildvcs=false", "-ldflags", "-s -w -X main.imageVersion=1.0.0",
                        "-o", "http-server", "main.go",
                    ],
                    timeoutSeconds: 180
                )
                try built.requireSuccess()
                let cwd = try #require(cli.workingDirectory)
                let attempt = UUID().uuidString
                let fileOnly = "literal space ; $dollar"
                let variables = [
                    "E2E_APP_ID=sh.wendy.e2e.http-native", "E2E_ATTEMPT=" + attempt,
                    "DISPLAY_UNIT=kelvin", "FILE_ONLY=" + fileOnly, "E2E_HTTP_PORT=\(port)",
                ]
                let url = "http://127.0.0.1:\(port)/?label=literal%20space"
                let pid = try await cli.withProcess(
                    executable: "/usr/bin/env",
                    arguments: variables + [cwd + "/http-server"],
                    timeoutSeconds: 30,
                    transcriptLimit: 1_048_576
                ) { process in
                    try await process.closeStdin()
                    try await AppsTCPFixture.wait(
                        cli,
                        host: "127.0.0.1",
                        port: port,
                        open: true,
                        seconds: 5
                    )
                    let result = try await AppsHTTPFixture.request(cli, url: url)
                    try result.requireSuccess()
                    #expect(!result.timedOut && result.stderr.isEmpty)
                    let legacy = try await AppsDeploymentFixture.command(
                        cli,
                        "curl --silent --show-error --fail --connect-timeout 2 --max-time 3 --noproxy '*' \(AppsDeploymentFixture.quote(url))"
                    )
                    try legacy.requireSuccess()
                    #expect(result.stdout == legacy.stdout && result.stderr == legacy.stderr)
                    let response = try #require(try await AppsHTTPFixture.response(cli, url: url))
                    #expect(response.app == "sh.wendy.e2e.http-native")
                    #expect(response.attempt == attempt)
                    #expect(response.version == "1.0.0")
                    #expect(response.unit == "kelvin" && response.fileOnly == fileOnly)
                    return await process.pid
                }
                let stopped = try await cli.run(
                    executable: "/bin/kill",
                    arguments: ["-0", String(pid)],
                    timeoutSeconds: 5
                )
                #expect(stopped.status.exitCode == 1 && !stopped.timedOut)
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
            }
        }

        /** A real refused loopback connection keeps curl's own nonzero status and maps to no response. */
        @Test
        func `maps a refused endpoint to no response without a wrapper timeout`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
                let result = try await AppsHTTPFixture.request(
                    cli,
                    url: "http://127.0.0.1:\(port)/"
                )
                #expect(result.status.exitCode == 7)
                #expect(!result.timedOut && result.stdout.isEmpty)
                #expect(!result.stderr.isEmpty)
                #expect(AppsHTTPFixture.decode(result) == nil)
            }
        }

        /** A declared local HTTP service failure keeps --fail's own exit 22 and separate error stream. */
        @Test
        func `rejects an HTTP error status before interpreting its body`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
                do {
                    let listener = try AppsLoopbackListener.make(port: UInt16(port))
                    defer { _ = Darwin.close(listener) }
                    let server = Task.detached {
                        try Self.reply(
                            listener,
                            body: Data("Declared unavailable local control\n".utf8),
                            path: "/unavailable",
                            status: "503 Service Unavailable"
                        )
                    }
                    let client: Result<WendyE2EShellResult, any Error>
                    do {
                        client = .success(
                            try await AppsHTTPFixture.request(
                                cli,
                                url: "http://127.0.0.1:\(port)/unavailable"
                            )
                        )
                    } catch {
                        server.cancel()
                        client = .failure(error)
                    }
                    let completed = await server.result
                    try completed.get()
                    let result = try client.get()
                    #expect(result.status.exitCode == 22 && !result.timedOut)
                    #expect(result.stdout.isEmpty && !result.stderr.isEmpty)
                    #expect(AppsHTTPFixture.decode(result) == nil)
                }
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
            }
        }

        /** An actual listening socket sends no HTTP bytes; curl's three-second budget expires first. */
        @Test
        func `keeps the curl network timeout distinct from the native outer deadline`() async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
                do {
                    let listener = try AppsLoopbackListener.make(port: UInt16(port))
                    defer { _ = Darwin.close(listener) }
                    let start = ContinuousClock.now
                    let result = try await AppsHTTPFixture.request(
                        cli,
                        url: "http://127.0.0.1:\(port)/"
                    )
                    let elapsed = start.duration(to: .now)
                    #expect(result.status.exitCode == 28)
                    #expect(!result.timedOut && result.stdout.isEmpty)
                    #expect(!result.stderr.isEmpty)
                    #expect(elapsed >= .milliseconds(2_500) && elapsed < .seconds(8))
                    #expect(AppsHTTPFixture.decode(result) == nil)
                }
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
            }
        }

        /** HTTP success with actual malformed body bytes is distinct from transport/setup failure. */
        @Test
        func `maps a successfully transferred malformed HTTP body to no response`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
                let body = Data("not JSON\n".utf8)
                try AppsFixtureFiles.withRoot(cli) { try $0.write(body, to: "malformed-body") }
                let input = try AppsFixtureFiles.withRoot(cli) { try $0.read("malformed-body") }
                do {
                    let listener = try AppsLoopbackListener.make(port: UInt16(port))
                    defer { _ = Darwin.close(listener) }
                    let server = Task.detached { try Self.reply(listener, body: input) }
                    let client: Result<WendyE2EShellResult, any Error>
                    do {
                        client = .success(
                            try await AppsHTTPFixture.request(
                                cli,
                                url: "http://127.0.0.1:\(port)/malformed"
                            )
                        )
                    } catch {
                        server.cancel()
                        client = .failure(error)
                    }
                    let completed = await server.result
                    try completed.get()
                    let result = try client.get()
                    try result.requireSuccess()
                    #expect(!result.timedOut && result.stderr.isEmpty)
                    #expect(Data(result.stdout.utf8) == input)
                    #expect(AppsHTTPFixture.decode(result) == nil)
                }
                try await AppsTCPFixture.requireUnusedPort(cli, host: "127.0.0.1", port: port)
            }
        }

        private enum ReceiverFailure: Error { case socket, deadline, request }

        private static func port() throws -> Int {
            let port = try #require(
                Int(ProcessInfo.processInfo.environment["WENDY_E2E_APPS_HTTP_CONTROL_PORT"] ?? "")
            )
            try #require((1024...65535).contains(port))
            return port
        }

        private static func ready(
            _ fd: Int32,
            event: Int16,
            deadline: ContinuousClock.Instant
        ) throws {
            while true {
                try Task.checkCancellation()
                guard ContinuousClock.now < deadline else { throw ReceiverFailure.deadline }
                var item = pollfd(fd: fd, events: event, revents: 0)
                let result = Darwin.poll(&item, 1, 100)
                if result > 0 { return }
                if result < 0 && errno != EINTR { throw ReceiverFailure.socket }
            }
        }

        private static func reply(
            _ listener: Int32,
            body: Data,
            path: String = "/malformed",
            status: String = "200 OK"
        ) throws {
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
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
            var request = Data()
            var buffer = [UInt8](repeating: 0, count: 8192)
            while request.range(of: Data("\r\n\r\n".utf8)) == nil {
                try ready(peer, event: Int16(POLLIN), deadline: deadline)
                let count = Darwin.recv(peer, &buffer, buffer.count, 0)
                if count < 0 && (errno == EAGAIN || errno == EINTR) { continue }
                guard count > 0, count <= 8192 - request.count else {
                    throw ReceiverFailure.request
                }
                request.append(contentsOf: buffer.prefix(count))
            }
            guard String(decoding: request, as: UTF8.self).hasPrefix("GET \(path) HTTP/1.1\r\n")
            else {
                throw ReceiverFailure.request
            }
            let response = Array(
                Data(
                    "HTTP/1.1 \(status)\r\nContent-Type: application/json\r\nContent-Length: \(body.count)\r\nConnection: close\r\n\r\n"
                        .utf8
                ) + body
            )
            var sent = 0
            while sent < response.count {
                try ready(peer, event: Int16(POLLOUT), deadline: deadline)
                let count = response.withUnsafeBytes {
                    Darwin.send(peer, $0.baseAddress!.advanced(by: sent), response.count - sent, 0)
                }
                if count < 0 && (errno == EAGAIN || errno == EINTR) { continue }
                guard count > 0 else { throw ReceiverFailure.socket }
                sent += count
            }
        }
    }
#endif
