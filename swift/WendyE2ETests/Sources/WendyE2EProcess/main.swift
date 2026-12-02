import Foundation

#if os(Linux) || os(macOS)
    import CWendyProcess
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif
    import WendyE2ETesting

    func supervise(_ command: WendyOwnedCommand, at directory: URL) throws -> WendyOwnedExit {
        guard command.timeoutSeconds > 0, command.arguments.first == "/bin/sh",
            wendy_prepare_supervisor() == 0
        else { throw SupervisionFailure() }
        let deadline = ContinuousClock.now.advanced(by: .seconds(command.timeoutSeconds))
        let cancel = directory.appendingPathComponent("cancel").path
        // Child pipes stop at the supervisor. Even a process outside the owned group
        // retaining a writer cannot keep the caller waiting for transport EOF.
        let stdout = try OutputRelay(destination: STDOUT_FILENO)
        let stderr = try OutputRelay(destination: STDERR_FILENO)
        let pid = try spawnGroup(command.arguments, stdout: stdout.writer, stderr: stderr.writer)
        try? stdout.closeWriter()
        try? stderr.closeWriter()
        let receipt = try finishOwnedGroup(pid: pid, deadline: deadline, cancelPath: cancel) {
            stdout.forwardAvailable()
            stderr.forwardAvailable()
        }
        stdout.forwardAvailable()
        stderr.forwardAvailable()
        guard !stdout.failed && !stderr.failed else { throw SupervisionFailure() }
        return receipt
    }

    do {
        if CommandLine.arguments.dropFirst().first == "--exec-environment" {
            try execWithEnvironment(CommandLine.arguments.dropFirst(2))
        }
        let lease = try SuiteLease.register()
        defer { if let lease { close(lease) } }
        if CommandLine.arguments.count == 3 && CommandLine.arguments[1] == "--local-chat-holder" {
            try LocalChatRoleEntry.hold(nonce: CommandLine.arguments[2])
            exit(0)
        }
        if CommandLine.arguments.count == 3 && CommandLine.arguments[1] == "--local-chat-role" {
            try LocalChatRoleEntry.run(requestPath: CommandLine.arguments[2])
        }
        if CommandLine.arguments.count == 3 && CommandLine.arguments[1] == "--live" {
            signal(SIGPIPE, SIG_IGN)
            try runLiveSupervisor(
                at: URL(fileURLWithPath: CommandLine.arguments[2], isDirectory: true)
            )
            exit(0)
        }
        guard CommandLine.arguments.count == 2 else { throw SupervisionFailure() }
        let directory = URL(fileURLWithPath: CommandLine.arguments[1], isDirectory: true)
        let command = try JSONDecoder().decode(
            WendyOwnedCommand.self,
            from: FileHandle.standardInput.readDataToEndOfFile()
        )
        signal(SIGPIPE, SIG_IGN)
        let receipt = try supervise(command, at: directory)
        try JSONEncoder().encode(receipt).write(
            to: directory.appendingPathComponent("exit"),
            options: .withoutOverwriting
        )
    } catch {
        if let failure = error as? SupervisionFailure {
            FileHandle.standardError.write(Data((failure.description + "\n").utf8))
        }
        exit(125)
    }
#else
    exit(125)
#endif
