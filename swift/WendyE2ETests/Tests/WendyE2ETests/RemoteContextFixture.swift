#if os(macOS) || os(Linux)
    import Foundation
    import WendyE2ETesting

    // Transport mechanics only. The same Fixture and Swift verdicts remain in
    // charge of privacy, state, exit and persistent-listener assertions.
    actor RemoteContextFixture {
        struct CloseFailure: Error {
            let primary: any Error
            let cleanup: any Error
        }
        struct HostExit: Error {
            let code: Int32
            let signal: Int32
            let timedOut: Bool
            let stderrBytes: Int
        }
        let process: WendyE2ELiveProcess
        private var pending: [UInt8] = []
        private var busy = false
        private var ended = false

        init(_ process: WendyE2ELiveProcess) { self.process = process }

        static func begin(
            _ cli: WendyE2ESession,
            tools: String,
            configurationFile: String? = ProcessInfo.processInfo.environment["WENDY_E2E_SSH_CONFIG"]
        ) async throws
            -> (RemoteContextFixture, ContextFixtureReply)
        {
            guard tools.hasPrefix("/"), !tools.contains("$"),
                cli.env["HOME"]?.hasPrefix("/") == true,
                cli.env["HOME"]?.contains("$") == false,
                cli.workingDirectory == cli.env["HOME"]! + "/work"
            else { throw ContextFixtureHostError.unsafeWorkspace }
            let process = try await cli.startSSHTransport(
                executable: tools + "/swift-e2e-testing",
                arguments: ["_context-fixture"],
                configurationFile: configurationFile
            )
            return try await handshake(process)
        }

        static func handshake(
            _ process: WendyE2ELiveProcess
        ) async throws
            -> (RemoteContextFixture, ContextFixtureReply)
        {
            let remote = RemoteContextFixture(process)
            do { return (remote, try await remote.readReply()) } catch {
                do { try await remote.close() } catch let cleanup {
                    throw CloseFailure(primary: error, cleanup: cleanup)
                }
                throw error
            }
        }

        func call(_ request: ContextFixtureRequest) async throws -> ContextFixtureReply {
            guard !busy, !ended else { throw ContextFixtureHostError.invalidProtocol }
            busy = true
            defer { busy = false }
            var bytes = try JSONEncoder().encode(request)
            guard bytes.count <= 2 * 1024 * 1024 else {
                throw ContextFixtureHostError.invalidProtocol
            }
            bytes.append(10)
            let deadline = ContinuousClock.now.advanced(by: .seconds(12))
            try await process.write(Array(bytes), deadline: deadline)
            return try await readReply(deadline: deadline)
        }

        func close() async throws {
            if ended { return }
            ended = true
            // Let the host observe EOF and finish its independently bounded CLI
            // before stopping the local SSH transport. Cleanup cannot claim a
            // remote acknowledgement from a local client PID alone.
            let process = process
            let task = Task.detached {
                do {
                    try await process.closeStdin()
                    let exit = try await process.wait(deadline: .now.advanced(by: .seconds(13)))
                    let stderr = try await process.stderrSnapshot()
                    guard exit.isSuccess, stderr.isEmpty else {
                        throw HostExit(
                            code: exit.code,
                            signal: exit.signal,
                            timedOut: exit.timedOut,
                            stderrBytes: stderr.count
                        )
                    }
                } catch {
                    do { try await process.cleanup() } catch let cleanup {
                        throw CloseFailure(primary: error, cleanup: cleanup)
                    }
                    throw error
                }
            }
            try await task.value
        }

        private func readReply(
            deadline: ContinuousClock.Instant = .now.advanced(by: .seconds(12))
        ) async throws -> ContextFixtureReply {
            while true {
                guard pending.count <= 2 * 1024 * 1024 else {
                    throw ContextFixtureHostError.invalidProtocol
                }
                if let end = pending.firstIndex(of: 10) {
                    let bytes = Data(pending[..<end])
                    pending.removeFirst(end + 1)
                    return try JSONDecoder().decode(ContextFixtureReply.self, from: bytes)
                }
                guard let bytes = try await process.readStdout(deadline: deadline)
                else { throw ContextFixtureHostError.invalidProtocol }
                pending.append(contentsOf: bytes)
            }
        }
    }
#endif
