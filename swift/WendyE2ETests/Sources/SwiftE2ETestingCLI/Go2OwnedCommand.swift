import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2OwnedCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-owned-command",
        abstract: "Run one bounded Go2 replay command with owned process cleanup.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Maximum command runtime in seconds (1–600).")
    var timeout = 120

    @Option(name: .long, help: "New file that receives merged command output.")
    var log: String

    @Argument(parsing: .remaining, help: "Command and arguments after --.")
    var command: [String]

    mutating func run() async throws {
        let status = try await Self.execute(
            command: command,
            timeoutSeconds: timeout,
            log: URL(fileURLWithPath: log)
        )
        if status != 0 { throw ExitCode(rawValue: status) }
    }

    static func execute(
        command: [String],
        timeoutSeconds: Int,
        log: URL,
        environment: [String: String]? = nil,
        maximumTimeoutSeconds: Int = 600
    ) async throws -> Int32 {
        guard (1...86400).contains(maximumTimeoutSeconds),
            (1...maximumTimeoutSeconds).contains(timeoutSeconds), !command.isEmpty,
            ([log.path] + command).allSatisfy({ !$0.utf8.contains(0) })
        else { throw ValidationError("Invalid timeout, log path, or command.") }

        let output = try OwnedCommandLog(url: log)
        let signals = OwnedCommandSignals()
        #if os(Linux) || os(macOS)
            signal(SIGINT, SIG_IGN)
            signal(SIGTERM, SIG_IGN)
            let interrupt = DispatchSource.makeSignalSource(signal: SIGINT, queue: .global())
            let terminate = DispatchSource.makeSignalSource(signal: SIGTERM, queue: .global())
            interrupt.setEventHandler { Task { await signals.receive(SIGINT) } }
            terminate.setEventHandler { Task { await signals.receive(SIGTERM) } }
            interrupt.resume()
            terminate.resume()
            defer {
                interrupt.cancel()
                terminate.cancel()
                signal(SIGINT, SIG_DFL)
                signal(SIGTERM, SIG_DFL)
            }
        #endif

        do {
            let status = try await WendyE2ESession.with(.current) { session in
                try await session.withProcess(
                    executable: command[0],
                    arguments: Array(command.dropFirst()),
                    environment: environment,
                    mode: .mergedPipes,
                    capture: .streaming,
                    timeoutSeconds: Double(timeoutSeconds + 15),
                    terminationGraceSeconds: 3,
                    transcriptLimit: 256 * 1024,
                    recording: .privateCommand
                ) { process in
                    await signals.register(process)
                    let deadline = ContinuousClock.now.advanced(by: .seconds(timeoutSeconds))
                    let drainDeadline = deadline.advanced(by: .seconds(15))
                    let reader = Task {
                        while let bytes = try await process.readStdout(deadline: drainDeadline) {
                            try await output.append(bytes)
                        }
                    }

                    do {
                        _ = try await process.wait(deadline: deadline)
                    } catch let error as WendyE2ELiveProcessError {
                        guard error == .deadlineExceeded(operation: "wait") else { throw error }
                        try await process.cleanup()
                    }

                    try await reader.value
                    if let signal = await signals.received {
                        return 128 + signal
                    }
                    if ContinuousClock.now >= deadline {
                        return 124
                    }
                    let exit = try await process.wait(deadline: drainDeadline)
                    return exit.signal == 0 ? exit.code : 128 + exit.signal
                }
            }
            try await output.close()
            return status
        } catch {
            try? await output.close()
            throw error
        }
    }
}

private actor OwnedCommandSignals {
    private var process: WendyE2ELiveProcess?
    private(set) var received: Int32?

    func register(_ process: WendyE2ELiveProcess) async {
        self.process = process
        if received != nil { try? await process.cleanup() }
    }

    func receive(_ signal: Int32) async {
        received = signal
        if let process { try? await process.cleanup() }
    }
}

private actor OwnedCommandLog {
    private let handle: FileHandle

    init(url: URL) throws {
        #if os(Linux) || os(macOS)
            let descriptor = open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o600)
            guard descriptor >= 0 else {
                throw WendyE2ELiveProcessError.systemCall(operation: "create-log", code: errno)
            }
            handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
        #else
            throw WendyOwnedProcessError.unsupportedMachine
        #endif
    }

    func append(_ bytes: [UInt8]) throws {
        try handle.write(contentsOf: Data(bytes))
    }

    func close() throws {
        try handle.close()
    }
}
