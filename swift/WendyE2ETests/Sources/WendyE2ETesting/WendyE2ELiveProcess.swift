import Foundation
import Subprocess

#if os(macOS) || os(Linux)
    import CWendyProcess
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    public enum WendyE2EProcessMode: Sendable {
        case pipes
        /// Stdout and stderr share one pipe without terminal behavior.
        case mergedPipes
        /// Stdout and stderr are merged by the terminal, as with a real terminal.
        case pty(rows: UInt16, columns: UInt16, term: String = "xterm-256color")
    }

    public enum WendyE2EProcessCapture: Sendable, Equatable {
        /// Retain the complete transcript up to transcriptLimit (required for PTY).
        case boundedTranscript
        /// Pipes only: retain unconsumed stdout and stderr independently, each
        /// bounded by transcriptLimit. The caller owns the delivered transcript.
        case streaming
    }

    public struct WendyE2EProcessExit: Sendable, Equatable {
        public let pid: Int32
        /// -1 when terminated by a signal.
        public let code: Int32
        /// Zero for a normal exit.
        public let signal: Int32
        public let timedOut: Bool
        /// Natural-exit observation before supervisor intervention, excluding
        /// the still-unreaped leader. Nil means indeterminate, intervened before
        /// observing exit, or a legacy receipt; it never claims a clean exit.
        public internal(set) var descendantCleanupRequired: Bool? = nil
        /// Original-group observation after a successfully delivered leader-only
        /// SIGINT and before automatic cleanup. False means no descendant was
        /// observed; true means cleanup was needed. Nil covers no interrupt,
        /// timeout, cancellation, other intervention, unknown or legacy receipts.
        /// This does not establish a natural or successful foreground exit.
        public internal(set) var descendantCleanupRequiredAfterLeaderInterrupt: Bool? = nil
        public var isSuccess: Bool { code == 0 && signal == 0 && !timedOut }

        /// Opt-in assertion for foreground journeys; ordinary cleanup semantics
        /// and isSuccess remain available to other callers.
        public func requireCleanForegroundExit() throws {
            guard isSuccess else {
                throw WendyE2ELiveProcessError.uncleanForegroundExit(
                    code: code,
                    signal: signal,
                    timedOut: timedOut
                )
            }
            guard let descendantCleanupRequired else {
                throw WendyE2ELiveProcessError.descendantObservationIndeterminate
            }
            guard !descendantCleanupRequired else {
                throw WendyE2ELiveProcessError.descendantCleanupRequired
            }
        }
    }

    public struct WendyE2ETerminalAttributes: Sendable, Equatable {
        public let inputFlags, outputFlags, controlFlags, localFlags: UInt64
        public let inputSpeed, outputSpeed: UInt64
        public let controlCharacters: [UInt8]
        public var isCanonical: Bool { localFlags & UInt64(ICANON) != 0 }
        public var echoesInput: Bool { localFlags & UInt64(ECHO) != 0 }
    }

    public enum WendyE2ELiveProcessError: Error, Sendable, Equatable {
        case uncleanForegroundExit(code: Int32, signal: Int32, timedOut: Bool)
        case descendantCleanupRequired
        case descendantObservationIndeterminate
        case invalidConfiguration
        case deadlineExceeded(operation: String)
        case outputLimitExceeded(limit: Int)
        case pendingOutputLimitExceeded(stream: String, limit: Int)
        case systemCall(operation: String, code: Int32)
        case supervisorFailed(code: Int32)
        case alreadyExited
        case stdinClosed
        case notPTY
        case ptyRequiresSendEOF
        case ptyEOFRequiresCanonicalMode
    }

    /// One owned local child. All reads and the ready-byte barrier use the same actor.
    /// The independent supervisor enforces the wall-clock bound even if a caller stops
    /// reading. Call cleanup (or use withProcess) to finish early and reap descendants.
    public actor WendyE2ELiveProcess {
        public private(set) var pid: Int32 = -1
        public private(set) var initialTerminalAttributes: WendyE2ETerminalAttributes?

        /// Nil means EOF; a deadline throws and does not masquerade as EOF.
        public func readStdout(deadline: ContinuousClock.Instant) async throws -> [UInt8]? {
            while true {
                try await checkCancellation()
                try pump()
                try checkFailure()
                if !pending.isEmpty {
                    let bytes = pending
                    pending.removeAll(keepingCapacity: true)
                    return bytes
                }
                if stdoutEOF { return nil }
                guard .now < deadline else {
                    throw WendyE2ELiveProcessError.deadlineExceeded(operation: "read")
                }
                try await pause()
            }
        }

        /// Synchronously drains the kernel pipe to EAGAIN before taking the snapshot.
        /// No background reader owns bytes outside this actor. Includes partial frames.
        public func consumeReadyStdout() async throws -> [UInt8] {
            try await checkCancellation()
            try pump()
            try checkFailure()
            let bytes = pending
            pending.removeAll(keepingCapacity: true)
            return bytes
        }

        /// Stderr is continuously drained, independently of stdout consumption.
        /// Diagnostic snapshots remain readable after a stream failure. Streaming
        /// mode returns pending bytes, not a lifetime transcript.
        public func stderrSnapshot() async throws -> [UInt8] {
            try pump()
            return stderr
        }

        public func stdoutSnapshot() async throws -> [UInt8] {
            try pump()
            return capture == .streaming ? pending : stdout
        }

        /// Delivers stderr without consuming its complete transcript in bounded
        /// mode. Streaming mode releases these bytes from its pending budget.
        public func consumeReadyStderr() async throws -> [UInt8] {
            try pump()
            if capture == .streaming {
                let bytes = stderr
                stderr.removeAll(keepingCapacity: true)
                return bytes
            }
            let bytes = Array(stderr.dropFirst(stderrDelivered))
            stderrDelivered = stderr.count
            return bytes
        }

        public func write(_ bytes: [UInt8], deadline: ContinuousClock.Instant) async throws {
            guard input != nil else { throw WendyE2ELiveProcessError.stdinClosed }
            var offset = 0
            while offset < bytes.count {
                try await checkCancellation()
                try pump()
                try checkFailure()
                // Every suspension permits closeStdin or cleanup to close the
                // handle. Borrow the current handle only for this synchronous
                // write; neither a FileHandle nor its fd may span an await.
                guard let input else { throw WendyE2ELiveProcessError.stdinClosed }
                guard exitReceipt == nil else { throw WendyE2ELiveProcessError.alreadyExited }
                guard .now < deadline else {
                    throw WendyE2ELiveProcessError.deadlineExceeded(operation: "write")
                }
                let count = bytes.withUnsafeBytes { buffer in
                    wendy_live_write(
                        input.fileDescriptor,
                        buffer.baseAddress!.advanced(by: offset),
                        bytes.count - offset
                    )
                }
                if count > 0 {
                    offset += count
                } else if count < 0 && errno == EINTR {
                    continue
                } else if count < 0 && (errno == EAGAIN || errno == EWOULDBLOCK) {
                    try await pause()
                } else {
                    throw WendyE2ELiveProcessError.systemCall(
                        operation: "write",
                        code: count == 0 ? EIO : errno
                    )
                }
            }
        }

        /// A pipe supports half-close. A PTY does not: use sendEOF in canonical mode.
        public func closeStdin() throws {
            guard !isPTY else { throw WendyE2ELiveProcessError.ptyRequiresSendEOF }
            try input?.close()
            input = nil
        }

        public func sendEOF(deadline: ContinuousClock.Instant) async throws {
            let attributes = try terminalAttributes()
            guard attributes.isCanonical else {
                throw WendyE2ELiveProcessError.ptyEOFRequiresCanonicalMode
            }
            try await write([attributes.controlCharacters[Int(VEOF)]], deadline: deadline)
        }

        /// The supervisor signals the actual child while its PID remains unreaped.
        /// Cleanup signals the whole owned group; this method targets only the child.
        public func signal(_ number: Int32, deadline: ContinuousClock.Instant) async throws {
            try await requestSignal(number, group: false, deadline: deadline)
        }

        /// Sends SIGINT to the original owned group while the supervisor pins
        /// its unreaped leader. This is separate from leader-only signal(_:).
        /// An ended process or expired deadline fails before writing a request.
        public func interruptGroup(deadline: ContinuousClock.Instant) async throws {
            try await requestSignal(SIGINT, group: true, deadline: deadline)
        }

        /// Changes this PTY's actual geometry. The kernel delivers SIGWINCH to
        /// its foreground process group; callers observe the resulting repaint.
        public func resize(rows: UInt16, columns: UInt16) throws {
            guard isPTY else { throw WendyE2ELiveProcessError.notPTY }
            guard rows > 0, columns > 0 else {
                throw WendyE2ELiveProcessError.invalidConfiguration
            }
            try pump()
            try checkFailure()
            guard exitReceipt == nil, let output else {
                throw WendyE2ELiveProcessError.alreadyExited
            }
            let error = wendy_live_resize(output.fileDescriptor, rows, columns)
            guard error == 0 else {
                throw WendyE2ELiveProcessError.systemCall(operation: "resize", code: error)
            }
        }

        /// Returns actual slave state, including the final state retained after reap.
        public func terminalAttributes() throws -> WendyE2ETerminalAttributes {
            guard isPTY else { throw WendyE2ELiveProcessError.notPTY }
            if let slave {
                do { return try Self.attributes(of: slave.fileDescriptor) } catch {
                    // Darwin revokes slave descriptors on controlling-session exit;
                    // the master still observes this same terminal's termios state.
                    if let output { return try Self.attributes(of: output.fileDescriptor) }
                    throw error
                }
            }
            guard let finalTerminalAttributes else { throw WendyE2ELiveProcessError.notPTY }
            return finalTerminalAttributes
        }

        /// Requires both supervisor reaping and output EOF. Does not require exit zero.
        public func wait(deadline: ContinuousClock.Instant) async throws -> WendyE2EProcessExit {
            while true {
                try await checkCancellation()
                try pump()
                if let exitReceipt, stdoutEOF, stderrEOF {
                    await finalize()
                    try checkFailure()
                    return exitReceipt
                }
                guard .now < deadline else {
                    throw WendyE2ELiveProcessError.deadlineExceeded(operation: "wait")
                }
                try await pause()
            }
        }

        /// Cancellation-independent TERM/grace/KILL, drain, record and reap.
        public func cleanup() async throws {
            let task = Task.detached { try await self.finishCleanup() }
            try await task.value
        }

        // MARK: - Internal

        init(
            session: WendyE2ESession,
            argv: [String],
            command: String,
            prefix: [String],
            environment: [String: String]?,
            mode: WendyE2EProcessMode,
            capture: WendyE2EProcessCapture,
            timeoutSeconds: Double,
            terminationGraceSeconds: Double,
            transcriptLimit: Int,
            recording: WendyProcessRecording,
            runnerURL: URL,
            temporaryDirectory: URL? = nil
        ) throws {
            guard timeoutSeconds.isFinite, timeoutSeconds >= 0.001, timeoutSeconds <= 86400,
                terminationGraceSeconds.isFinite, terminationGraceSeconds >= 0,
                terminationGraceSeconds <= 120,
                transcriptLimit > 0, !argv.isEmpty
            else { throw WendyE2ELiveProcessError.invalidConfiguration }
            self.session = session
            self.command = command
            self.prefix = prefix
            self.environment = environment
            self.recording = recording
            self.transcriptLimit = transcriptLimit
            self.capture = capture
            self.cleanupSeconds = terminationGraceSeconds + 5
            self.directory = (temporaryDirectory ?? FileManager.default.temporaryDirectory)
                .appendingPathComponent("wendy-live-\(UUID().uuidString)")
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let process = Process()
            self.process = process
            process.executableURL = runnerURL
            process.arguments = ["--live", directory.path]
            // The supervisor belongs to the outer suite even when the child
            // requests an exact environment. A child-provided value must not
            // replace or invent that suite's private lease.
            var supervisorEnvironment = environment ?? ProcessInfo.processInfo.environment
            supervisorEnvironment["WENDY_E2E_PROCESS_LEASE"] =
                ProcessInfo.processInfo.environment["WENDY_E2E_PROCESS_LEASE"]
            process.environment = supervisorEnvironment
            var parentHandles: [FileHandle] = []
            do {
                switch mode {
                case .pipes:
                    self.isPTY = false
                    let stdin = Pipe()
                    let stdout = Pipe()
                    let stderr = Pipe()
                    process.standardInput = stdin
                    process.standardOutput = stdout
                    process.standardError = stderr
                    self.input = stdin.fileHandleForWriting
                    self.output = stdout.fileHandleForReading
                    self.errorOutput = stderr.fileHandleForReading
                    parentHandles = [
                        stdin.fileHandleForReading, stdout.fileHandleForWriting,
                        stderr.fileHandleForWriting,
                    ]
                case .mergedPipes:
                    self.isPTY = false
                    let stdin = Pipe()
                    let output = Pipe()
                    process.standardInput = stdin
                    process.standardOutput = output
                    process.standardError = output
                    self.input = stdin.fileHandleForWriting
                    self.output = output.fileHandleForReading
                    self.errorOutput = nil
                    parentHandles = [stdin.fileHandleForReading, output.fileHandleForWriting]
                case .pty(let rows, let columns, let term):
                    guard capture == .boundedTranscript, rows > 0, columns > 0,
                        !term.isEmpty, !term.utf8.contains(0)
                    else {
                        throw WendyE2ELiveProcessError.invalidConfiguration
                    }
                    self.isPTY = true
                    var master: Int32 = -1
                    var slave: Int32 = -1
                    let error = wendy_live_openpty(&master, &slave, rows, columns)
                    guard error == 0 else {
                        throw WendyE2ELiveProcessError.systemCall(operation: "openpty", code: error)
                    }
                    let masterHandle = FileHandle(fileDescriptor: master, closeOnDealloc: true)
                    let slaveHandle = FileHandle(fileDescriptor: slave, closeOnDealloc: true)
                    self.input = masterHandle
                    self.output = masterHandle
                    self.slave = slaveHandle
                    self.initialTerminalAttributes = try Self.attributes(of: slave)
                    process.standardInput = slaveHandle
                    process.standardOutput = slaveHandle
                    process.standardError = slaveHandle
                    supervisorEnvironment["TERM"] = term
                    process.environment = supervisorEnvironment
                }
                let request = WendyLiveRequest(
                    arguments: argv,
                    timeoutSeconds: timeoutSeconds,
                    terminationGraceSeconds: terminationGraceSeconds,
                    controllingTTY: isPTY
                )
                let requestURL = directory.appendingPathComponent("request.json")
                try JSONEncoder().encode(request).write(to: requestURL, options: .atomic)
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o600],
                    ofItemAtPath: requestURL.path
                )
                for handle in [input, output, errorOutput].compactMap({ $0 }) {
                    let flags = fcntl(handle.fileDescriptor, F_GETFL)
                    guard flags >= 0, fcntl(handle.fileDescriptor, F_SETFL, flags | O_NONBLOCK) == 0
                    else {
                        throw WendyE2ELiveProcessError.systemCall(
                            operation: "nonblocking",
                            code: errno
                        )
                    }
                }
                try process.run()
                for handle in parentHandles { try? handle.close() }
            } catch {
                for handle in parentHandles { try? handle.close() }
                try? input?.close()
                if !isPTY { try? output?.close() }
                try? errorOutput?.close()
                try? slave?.close()
                try? FileManager.default.removeItem(at: directory)
                throw error
            }
        }

        func begin() async throws {
            Task { await self.monitor() }
            do {
                let deadline = ContinuousClock.now.advanced(by: .seconds(5))
                while pid < 0 {
                    try await checkCancellation()
                    try pump()
                    try checkFailure()
                    let started = directory.appendingPathComponent("started")
                    if FileManager.default.fileExists(atPath: started.path) {
                        pid = try JSONDecoder().decode(Int32.self, from: Data(contentsOf: started))
                        return
                    }
                    guard process.isRunning else {
                        throw WendyE2ELiveProcessError.supervisorFailed(
                            code: process.terminationStatus
                        )
                    }
                    guard .now < deadline else {
                        throw WendyE2ELiveProcessError.deadlineExceeded(operation: "launch")
                    }
                    try await pause()
                }
            } catch {
                try await cleanup()
                throw error
            }
        }

        // MARK: - Private

        private let session: WendyE2ESession
        private let command: String
        private let prefix: [String]
        private let environment: [String: String]?
        private let recording: WendyProcessRecording
        private let directory: URL
        private let process: Process
        private let transcriptLimit: Int
        private let capture: WendyE2EProcessCapture
        private let cleanupSeconds: Double
        private var isPTY = false
        private var input: FileHandle?
        private var output: FileHandle?
        private var errorOutput: FileHandle?
        private var slave: FileHandle?
        private var finalTerminalAttributes: WendyE2ETerminalAttributes?
        private var pending: [UInt8] = []
        private var stdout: [UInt8] = []
        private var stderr: [UInt8] = []
        private var stderrDelivered = 0
        private var stdoutEOF = false
        private var stderrEOF = false
        private var exitReceipt: WendyE2EProcessExit?
        private var failure: WendyE2ELiveProcessError?
        private var sequence: UInt64 = 0
        private var signalPending = false
        private var signalReceipt: WendyLiveSignalReceipt?
        private var finalization: Task<Void, Never>?
        private var finalized = false
        private let startedAt = ContinuousClock.now

        private func pump() throws {
            let signalReceiptURL = directory.appendingPathComponent("signal-receipt")
            if FileManager.default.fileExists(atPath: signalReceiptURL.path) {
                signalReceipt = try JSONDecoder().decode(
                    WendyLiveSignalReceipt.self,
                    from: Data(contentsOf: signalReceiptURL)
                )
            }
            try drainStreams()
            if !process.isRunning && exitReceipt == nil {
                if let slave {
                    do {
                        do {
                            finalTerminalAttributes = try Self.attributes(of: slave.fileDescriptor)
                        } catch {
                            if let output {
                                finalTerminalAttributes = try Self.attributes(
                                    of: output.fileDescriptor
                                )
                            } else {
                                throw error
                            }
                        }
                    } catch let error as WendyE2ELiveProcessError { failure = failure ?? error }
                    try slave.close()
                    self.slave = nil
                }
                let failureURL = directory.appendingPathComponent("failure")
                if FileManager.default.fileExists(atPath: failureURL.path) {
                    let reported = try JSONDecoder().decode(
                        WendyLiveFailure.self,
                        from: Data(contentsOf: failureURL)
                    )
                    failure =
                        failure ?? .systemCall(operation: reported.operation, code: reported.code)
                }
                // The owned group has been reaped. Drain its final queued bytes,
                // then close transport independently of an escaped foreign writer.
                // Such external services remain the caller's separate ownership.
                try drainStreams()
                stdoutEOF = true
                stderrEOF = true
                let exitURL = directory.appendingPathComponent("exit")
                if FileManager.default.fileExists(atPath: exitURL.path) {
                    let receipt = try JSONDecoder().decode(
                        WendyOwnedExit.self,
                        from: Data(contentsOf: exitURL)
                    )
                    pid = receipt.pid
                    exitReceipt = WendyE2EProcessExit(
                        pid: receipt.pid,
                        code: receipt.code,
                        signal: receipt.signal,
                        timedOut: receipt.timedOut,
                        descendantCleanupRequired: receipt.descendantCleanupRequired,
                        descendantCleanupRequiredAfterLeaderInterrupt:
                            receipt.descendantCleanupRequiredAfterLeaderInterrupt
                    )
                } else {
                    failure = failure ?? .supervisorFailed(code: process.terminationStatus)
                    // A failed supervisor is not a fabricated child success.
                    exitReceipt = WendyE2EProcessExit(
                        pid: pid,
                        code: -1,
                        signal: 0,
                        timedOut: false
                    )
                }
            }
        }

        private func drainStreams() throws {
            // Drain the streams independently: a full stdout buffer must not
            // prevent stderr diagnostics from reaching their separate budget.
            for (handle, terminal, stderrStream) in [
                (output, isPTY, false), (errorOutput, false, true),
            ] {
                do {
                    let eof = try drain(handle, terminal: terminal, stderrStream: stderrStream)
                    if stderrStream {
                        stderrEOF = stderrEOF || eof
                    } else {
                        stdoutEOF = stdoutEOF || eof
                    }
                } catch let error as WendyE2ELiveProcessError {
                    failure = failure ?? error
                    if !finalized { try requestTermination() }
                }
            }
        }

        private func drain(_ handle: FileHandle?, terminal: Bool, stderrStream: Bool) throws -> Bool
        {
            guard let handle else { return true }
            var buffer = [UInt8](repeating: 0, count: 16_384)
            while true {
                let count = buffer.withUnsafeMutableBytes {
                    read(handle.fileDescriptor, $0.baseAddress, $0.count)
                }
                if count > 0 {
                    // Retain every chunk before the next read, keeping allocation
                    // bounded even for a writer that never reaches EAGAIN.
                    try retain(Array(buffer.prefix(count)), stderrStream: stderrStream)
                } else if count == 0 || (count < 0 && terminal && errno == EIO) {
                    return true
                } else if errno == EINTR {
                    continue
                } else if errno == EAGAIN || errno == EWOULDBLOCK {
                    return false
                } else {
                    throw WendyE2ELiveProcessError.systemCall(operation: "read", code: errno)
                }
            }
        }

        private func retain(_ bytes: [UInt8], stderrStream: Bool) throws {
            let retained =
                capture == .streaming
                ? (stderrStream ? stderr.count : pending.count)
                : stdout.count + stderr.count
            let accepted = min(bytes.count, transcriptLimit - retained)
            let prefix = bytes.prefix(accepted)
            if stderrStream {
                stderr.append(contentsOf: prefix)
            } else {
                if capture == .boundedTranscript { stdout.append(contentsOf: prefix) }
                pending.append(contentsOf: prefix)
            }
            guard accepted == bytes.count else {
                if capture == .streaming {
                    throw WendyE2ELiveProcessError.pendingOutputLimitExceeded(
                        stream: stderrStream ? "stderr" : "stdout",
                        limit: transcriptLimit
                    )
                }
                throw WendyE2ELiveProcessError.outputLimitExceeded(limit: transcriptLimit)
            }
        }

        private func requestTermination() throws {
            try Data().write(to: directory.appendingPathComponent("terminate"), options: .atomic)
        }

        private func finishCleanup() async throws {
            if finalized {
                try checkFailure()
                return
            }
            if process.isRunning { try requestTermination() }
            let deadline = ContinuousClock.now.advanced(by: .seconds(cleanupSeconds))
            while process.isRunning || !stdoutEOF || !stderrEOF {
                try pump()
                guard .now < deadline else {
                    throw WendyE2ELiveProcessError.deadlineExceeded(operation: "cleanup")
                }
                try await Task.sleep(for: .milliseconds(5))
            }
            await finalize()
            try checkFailure()
        }

        private func monitor() async {
            while !finalized {
                do {
                    try pump()
                    if exitReceipt != nil && stdoutEOF && stderrEOF {
                        await finalize()
                        return
                    }
                    try await Task.sleep(for: .milliseconds(5))
                } catch {
                    failure = failure ?? .systemCall(operation: "monitor", code: EIO)
                    try? requestTermination()
                    // Keep draining and waiting for the supervisor; the hard deadline
                    // remains enforced independently of this task.
                    try? await Task.sleep(for: .milliseconds(10))
                }
            }
        }

        private func finalize() async {
            if let finalization {
                await finalization.value
                return
            }
            guard !finalized, let receipt = exitReceipt else { return }
            try? input?.close()
            if !isPTY { try? output?.close() }
            try? errorOutput?.close()
            input = nil
            output = nil
            errorOutput = nil
            let status: WendyE2EShellStatus = .init(
                receipt.signal == 0 ? .exited(receipt.code) : .signaled(receipt.signal)
            )
            var result = WendyE2EShellResult(
                machine: session.machine,
                command: command,
                processID: String(receipt.pid),
                status: status,
                duration: startedAt.duration(to: .now),
                stdout: capture == .streaming
                    ? "<streaming stdout transcript owned by caller; \(pending.count) bytes pending>"
                    : String(decoding: stdout, as: UTF8.self),
                stderr: capture == .streaming
                    ? "<streaming stderr transcript owned by caller; \(stderr.count) bytes pending>"
                    : String(decoding: stderr, as: UTF8.self)
            )
            result.timedOut = receipt.timedOut
            result.descendantCleanupRequired = receipt.descendantCleanupRequired
            result.descendantCleanupRequiredAfterLeaderInterrupt =
                receipt.descendantCleanupRequiredAfterLeaderInterrupt
            do { try FileManager.default.removeItem(at: directory) } catch {
                failure = failure ?? .systemCall(operation: "remove-control-directory", code: EIO)
            }
            let task = Task {
                await session.recordOwned(
                    result,
                    prefix: prefix,
                    recording: recording,
                    environment: environment
                )
            }
            finalization = task
            await task.value
            finalized = true
        }

        private func requestSignal(
            _ number: Int32,
            group: Bool,
            deadline: ContinuousClock.Instant
        ) async throws {
            try await checkCancellation()
            try pump()
            try checkFailure()
            guard exitReceipt == nil else { throw WendyE2ELiveProcessError.alreadyExited }
            guard .now < deadline else {
                throw WendyE2ELiveProcessError.deadlineExceeded(operation: "signal")
            }
            guard number > 0 && number < NSIG else {
                throw WendyE2ELiveProcessError.invalidConfiguration
            }
            guard !signalPending else { throw WendyE2ELiveProcessError.invalidConfiguration }
            signalPending = true
            defer { signalPending = false }
            sequence += 1
            let requestedSequence = sequence
            try JSONEncoder().encode(WendyLiveSignal(sequence: requestedSequence, number: number))
                .write(
                    to: directory.appendingPathComponent(group ? "group-interrupt" : "signal"),
                    options: .atomic
                )
            while true {
                try await checkCancellation()
                try pump()
                try checkFailure()
                if let receipt = signalReceipt, receipt.sequence == requestedSequence {
                    guard receipt.error == 0 else {
                        throw WendyE2ELiveProcessError.systemCall(
                            operation: "signal",
                            code: receipt.error
                        )
                    }
                    return
                }
                guard exitReceipt == nil else { throw WendyE2ELiveProcessError.alreadyExited }
                guard .now < deadline else {
                    throw WendyE2ELiveProcessError.deadlineExceeded(operation: "signal")
                }
                try await pause()
            }
        }

        private func checkFailure() throws {
            if let failure { throw failure }
        }

        private func checkCancellation() async throws {
            if Task.isCancelled {
                try await cleanup()
                throw CancellationError()
            }
        }

        private func pause() async throws {
            do { try await Task.sleep(for: .milliseconds(5)) } catch {
                try await cleanup()
                throw error
            }
        }

        private static func attributes(of fd: Int32) throws -> WendyE2ETerminalAttributes {
            var attributes = termios()
            guard tcgetattr(fd, &attributes) == 0 else {
                throw WendyE2ELiveProcessError.systemCall(operation: "tcgetattr", code: errno)
            }
            let characters = withUnsafeBytes(of: attributes.c_cc) { Array($0) }
            return WendyE2ETerminalAttributes(
                inputFlags: UInt64(attributes.c_iflag),
                outputFlags: UInt64(attributes.c_oflag),
                controlFlags: UInt64(attributes.c_cflag),
                localFlags: UInt64(attributes.c_lflag),
                inputSpeed: UInt64(cfgetispeed(&attributes)),
                outputSpeed: UInt64(cfgetospeed(&attributes)),
                controlCharacters: characters
            )
        }
    }
#endif
