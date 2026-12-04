import Foundation
import Testing
import WendyE2ETesting

#if os(macOS)
    import Darwin

    @Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal))
    struct AppsTCPFixtureTests {
        /** Normal system resolver and netcat reach a real owned listener; a closed endpoint is different. */
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_TCP_CONTROL_PORT"] != nil
            )
        )
        func `distinguishes actual localhost listeners occupied ports and refusals`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await cli.sh("true")
                let fd = try AppsLoopbackListener.make(port: UInt16(port))
                do {
                    #expect(try await AppsTCPFixture.probe(cli, host: "127.0.0.1", port: port))
                    #expect(try await AppsTCPFixture.probe(cli, host: "localhost", port: port))
                    await #expect(throws: AppsTCPFixture.Failure.occupied) {
                        try await AppsTCPFixture.requireUnusedPort(
                            cli,
                            host: "localhost",
                            port: port
                        )
                    }
                    try await AppsTCPFixture.wait(
                        cli,
                        host: "localhost",
                        port: port,
                        open: true,
                        seconds: 2
                    )
                } catch {
                    _ = Darwin.close(fd)
                    throw error
                }
                _ = Darwin.close(fd)
                #expect(try await !AppsTCPFixture.probe(cli, host: "127.0.0.1", port: port))
                try await AppsTCPFixture.requireUnusedPort(cli, host: "localhost", port: port)
                try await AppsTCPFixture.wait(
                    cli,
                    host: "localhost",
                    port: port,
                    open: false,
                    seconds: 2
                )
            }
        }

        /** A real listener closes after the wait starts; the retry loop observes the transition. */
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_TCP_CONTROL_PORT"] != nil
            )
        )
        func `waits for an actual later close with bounded retries`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await cli.sh("true")
                let fd = try AppsLoopbackListener.make(port: UInt16(port))
                // Ownership transfers to the joined child, including cancellation.
                try await withThrowingTaskGroup(of: Void.self) { group in
                    group.addTask {
                        defer { _ = Darwin.close(fd) }
                        try await Task.sleep(for: .milliseconds(500))
                    }
                    do {
                        let start = ContinuousClock.now
                        try await AppsTCPFixture.wait(
                            cli,
                            host: "127.0.0.1",
                            port: port,
                            open: false,
                            seconds: 3
                        )
                        #expect(start.duration(to: .now) >= .milliseconds(400))
                        #expect(start.duration(to: .now) < .seconds(5))
                        try await group.waitForAll()
                    } catch {
                        group.cancelAll()
                        throw error
                    }
                }
            }
        }

        /** An accepting listener stays healthy while a requested closed state times out. */
        @Test(
            .enabled(
                if: ProcessInfo.processInfo.environment["WENDY_E2E_APPS_TCP_CONTROL_PORT"] != nil
            )
        )
        func `refuses to report closure when the listener is still accepting`() async throws {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let port = try Self.port()
                try await cli.sh("true")
                let fd = try AppsLoopbackListener.make(port: UInt16(port))
                defer { _ = Darwin.close(fd) }
                try await withThrowingTaskGroup(of: Void.self) { group in
                    group.addTask {
                        while !Task.isCancelled {
                            var item = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
                            let count = Darwin.poll(&item, 1, 100)
                            if count > 0 {
                                let peer = Darwin.accept(fd, nil, nil)
                                if peer >= 0 { _ = Darwin.close(peer) }
                            } else if count < 0 && errno != EINTR {
                                throw AppsLoopbackListener.Failure.socket
                            }
                        }
                    }
                    do {
                        let start = ContinuousClock.now
                        await #expect(throws: AppsTCPFixture.Failure.waitExpired) {
                            try await AppsTCPFixture.wait(
                                cli,
                                host: "127.0.0.1",
                                port: port,
                                open: false,
                                seconds: 1
                            )
                        }
                        #expect(start.duration(to: .now) >= .seconds(1))
                        #expect(start.duration(to: .now) < .seconds(4))
                        #expect(try await AppsTCPFixture.probe(cli, host: "127.0.0.1", port: port))
                        group.cancelAll()
                        try await group.waitForAll()
                    } catch {
                        group.cancelAll()
                        throw error
                    }
                }
            }
        }

        /** Invalid setup and an elapsed native budget remain errors, never a successful unused-port result. */
        @Test
        func `keeps invalid setup and elapsed operation deadlines distinct from refusal`()
            async throws
        {
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                try await cli.sh("true")
                await #expect(throws: AppsTCPFixture.Failure.invalidInput) {
                    try await AppsTCPFixture.probe(cli, host: "", port: 12345)
                }
                await #expect(throws: AppsTCPFixture.Failure.invalidInput) {
                    try await AppsTCPFixture.probe(cli, host: "127.0.0.1", port: 0)
                }
                await #expect(throws: AppsTCPFixture.Failure.deadline) {
                    try await AppsTCPFixture.probe(
                        cli,
                        host: "127.0.0.1",
                        port: 12345,
                        deadline: .now.advanced(by: .seconds(-1))
                    )
                }
            }
        }

        private static func port() throws -> Int {
            let port = try #require(
                Int(ProcessInfo.processInfo.environment["WENDY_E2E_APPS_TCP_CONTROL_PORT"] ?? "")
            )
            try #require((1024...65535).contains(port))
            return port
        }
    }
#endif
