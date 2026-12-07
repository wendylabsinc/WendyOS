import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct OwnedCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "owned-command",
        abstract: "Run one bounded E2E command with owned process cleanup.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Maximum command runtime in seconds (1–600).")
    var timeout = 120

    @Option(
        name: .long,
        help: "Diagnostic appended to the log if the command reaches its deadline."
    )
    var timeoutMessage: String?

    @Option(name: .long, help: "New file that receives merged command output.")
    var log: String

    @Flag(name: .long, help: "Also stream merged output to stdout while recording it.")
    var streamOutput = false

    @Argument(parsing: .remaining, help: "Command and arguments after --.")
    var command: [String]

    mutating func run() async throws {
        let status: Int32
        do {
            status = try await Self.execute(
                command: command,
                timeoutSeconds: timeout,
                log: URL(fileURLWithPath: log),
                timeoutMessage: timeoutMessage,
                streamOutput: streamOutput
            )
        } catch {
            FileHandle.standardError.write(
                Data("Owned command supervision failed: \(error)\n".utf8)
            )
            throw ExitCode(rawValue: 125)
        }
        if status != 0 { throw ExitCode(rawValue: status) }
    }

    static func execute(
        command: [String],
        timeoutSeconds: Int,
        log: URL,
        timeoutMessage: String? = nil,
        streamOutput: Bool = false,
        environment: [String: String]? = nil,
        maximumTimeoutSeconds: Int = 600
    ) async throws -> Int32 {
        guard (1...86400).contains(maximumTimeoutSeconds),
            (1...maximumTimeoutSeconds).contains(timeoutSeconds), !command.isEmpty,
            ([log.path] + command).allSatisfy({ !$0.utf8.contains(0) })
        else { throw ValidationError("Invalid timeout, log path, or command.") }

        let output = try OwnedCommandLog(url: log, streamOutput: streamOutput)
        guard Self.resolvesExecutable(command[0], environment: environment) else {
            try await output.close()
            return 125
        }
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
                return try await session.withProcess(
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

                    let timedOut: Bool
                    do {
                        _ = try await process.wait(deadline: deadline)
                        timedOut = false
                    } catch let error as WendyE2ELiveProcessError {
                        guard error == .deadlineExceeded(operation: "wait") else { throw error }
                        timedOut = true
                        try await process.cleanup()
                    }

                    try await reader.value
                    if let signal = await signals.received {
                        return 128 + signal
                    }
                    if timedOut || ContinuousClock.now >= deadline {
                        if let timeoutMessage {
                            try await output.append(Array((timeoutMessage + "\n").utf8))
                        }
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

    private static func resolvesExecutable(
        _ executable: String,
        environment: [String: String]?
    ) -> Bool {
        let fileManager = FileManager.default
        if executable.contains("/") {
            return fileManager.isExecutableFile(atPath: executable)
        }

        let path: String
        if let environment {
            path = environment["PATH"] ?? "/bin:/usr/bin"
        } else {
            path = ProcessInfo.processInfo.environment["PATH"] ?? "/bin:/usr/bin"
        }
        return path.split(separator: ":", omittingEmptySubsequences: false).contains { directory in
            let directoryPath = directory.isEmpty ? "." : String(directory)
            return fileManager.isExecutableFile(
                atPath: URL(fileURLWithPath: directoryPath)
                    .appendingPathComponent(executable)
                    .path
            )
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
    private let streamOutput: Bool

    init(url: URL, streamOutput: Bool) throws {
        #if os(Linux) || os(macOS)
            let descriptor = open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o600)
            guard descriptor >= 0 else {
                throw WendyE2ELiveProcessError.systemCall(operation: "create-log", code: errno)
            }
            handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
            self.streamOutput = streamOutput
        #else
            throw WendyOwnedProcessError.unsupportedMachine
        #endif
    }

    func append(_ bytes: [UInt8]) throws {
        let data = Data(bytes)
        try handle.write(contentsOf: data)
        if streamOutput { try FileHandle.standardOutput.write(contentsOf: data) }
    }

    func close() throws {
        try handle.close()
    }
}
