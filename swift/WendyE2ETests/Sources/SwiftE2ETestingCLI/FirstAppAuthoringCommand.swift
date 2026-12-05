import ArgumentParser
import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

struct FirstAppAuthoringCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_first-app-authoring",
        shouldDisplay: false
    )
    @Argument(parsing: .captureForPassthrough) var arguments: [String] = []

    mutating func run() async throws {
        #if os(macOS) || os(Linux)
            if arguments == ["--capability"] || arguments == ["--package-capability"] {
                let runner = try WendyE2ESession.processRunnerPath()
                guard FileManager.default.isExecutableFile(atPath: runner) else {
                    throw ValidationError("Missing target process helper")
                }
                print(
                    arguments == ["--package-capability"]
                        ? "first-app-package-v1" : "first-app-authoring-v1"
                )
                return
            }
            let status: Int32
            do {
                switch arguments.first {
                case "package":
                    guard arguments.count == 2 else {
                        throw ValidationError("Expected a wheelhouse path")
                    }
                    try await installPackage(wheelhouse: arguments[1])
                    status = 0
                case "edit":
                    guard arguments.count == 2, let data = Data(base64Encoded: arguments[1]) else {
                        throw ValidationError("Invalid first-app edit request")
                    }
                    let changes = try JSONDecoder().decode([FirstAppChange].self, from: data)
                    try WorkspaceSnapshot.withCurrent { _, work in
                        try WorkspaceDirectory(fd: work).apply(changes, creation: .processUmask)
                    }
                    status = 0
                case "optimize", "run":
                    status = try await execute(
                        optimizer: arguments.first == "optimize",
                        args: Array(arguments.dropFirst())
                    )
                default: throw ValidationError("Unknown first-app operation")
                }
            } catch {
                FileHandle.standardError.write(Data("FIRST_APP_FIXTURE_ERROR\n".utf8))
                throw error
            }
            if status != 0 { throw ExitCode(status) }
        #else
            throw ValidationError("First-app authoring requires a POSIX CLI host")
        #endif
    }

    #if os(macOS) || os(Linux)
        private func installPackage(wheelhouse: String) async throws {
            let work = try WorkspaceSnapshot.withCurrent { _, _ in
                FileManager.default.currentDirectoryPath
            }
            let environment = ProcessInfo.processInfo.environment
            guard let temporary = environment["TMPDIR"], temporary.hasPrefix("/") else {
                throw ValidationError("Expected a CLI-side temporary directory")
            }
            let clean = environment.filter {
                !$0.key.hasPrefix("PYTHON") && !$0.key.hasPrefix("PIP_")
            }.merging([
                "PIP_CONFIG_FILE": "/dev/null", "PIP_NO_INDEX": "1",
                "PIP_DISABLE_PIP_VERSION_CHECK": "1",
            ]) { _, configured in configured }
            let result = try await WendyE2ESession.with(.current) { cli in
                try await FirstAppPythonPackage.install(
                    wheelhouse: wheelhouse,
                    work: work,
                    temporary: temporary
                ) { arguments, cwd in
                    let child = try await cli.run(
                        executable: "/bin/sh",
                        arguments: ["-c", #"cd "$1" && shift && exec "$@""#, "package", cwd]
                            + arguments,
                        environment: clean,
                        timeoutSeconds: 60,
                        requireUTF8: true,
                        recording: .privateCommand
                    )
                    if !child.status.isSuccess {
                        FileHandle.standardOutput.write(Data(child.stdout.utf8))
                        FileHandle.standardError.write(Data(child.stderr.utf8))
                        try child.requireSuccess()
                    }
                    return child
                }
            }
            let data = try JSONEncoder().encode(["stdout": result.stdout, "stderr": result.stderr])
            FileHandle.standardOutput.write(data)
        }

        private func execute(optimizer: Bool, args: [String]) async throws -> Int32 {
            // One target helper invocation owns one workload. The optimizer's
            // predecessor set its own umask before creating receipts and the child.
            let previousMask = optimizer ? umask(0o022) : nil
            defer { if let previousMask { _ = umask(previousMask) } }
            let process = ProcessInfo.processInfo.environment
            let home = try WorkspaceSnapshot.withCurrent { parent, _ in
                if optimizer {
                    if unlinkat(parent, "optimizer-exit", 0) != 0 && errno != ENOENT {
                        throw WorkspaceFileError.io
                    }
                    try WorkspaceDirectory(fd: parent).writeDirect(
                        Data(FileManager.default.currentDirectoryPath.utf8),
                        to: "optimizer-directory",
                        append: false,
                        limit: 1_048_576,
                        mode: 0o666,
                        requireSingleLink: true
                    )
                }
                guard let home = process["HOME"], !home.isEmpty else {
                    throw WorkspaceFileError.unsafePath
                }
                return home
            }
            let keys =
                optimizer
                ? ["HOME", "PATH", "GOCOVERDIR", "TMPDIR"]
                : [
                    "HOME", "PATH", "GOCOVERDIR", "TMPDIR", "TEMP", "TMP", "USERPROFILE", "APPDATA",
                    "LOCALAPPDATA", "SystemRoot",
                ]
            let env = process.filter { keys.contains($0.key) }.merging([
                "WENDY_CONFIG_DIR": home + "/.wendy", "WENDY_ANALYTICS": "false",
                "WENDY_NO_UPDATE_CHECK": "1", "WENDY_SECRET_STORE": "file", "CI": "1",
                "NO_COLOR": "1",
            ]) { _, configured in configured }
            let command = optimizer ? ["project", "optimize"] + args : args
            let seconds = optimizer ? 10 : 15
            let (exit, out, err) = try await WendyE2ESession.with(.current) { cli in
                try await cli.withProcess(
                    executable: "wendy",
                    arguments: command,
                    environment: env,
                    timeoutSeconds: Double(seconds),
                    transcriptLimit: .max,
                    recording: .privateCommand
                ) { child in
                    try await child.closeStdin()
                    let exit = try await child.wait(
                        deadline: .now.advanced(by: .seconds(seconds + 5))
                    )
                    return try await (exit, child.stdoutSnapshot(), child.stderrSnapshot())
                }
            }
            if exit.timedOut {
                FileHandle.standardError.write(
                    Data(
                        (optimizer
                            ? "Optimizer command timed out after 10 seconds\n"
                            : "FIRST_APP_COMMAND_TIMED_OUT").utf8
                    )
                )
                return optimizer ? 1 : 124
            }
            let code = exit.signal == 0 ? exit.code : -exit.signal
            if optimizer {
                try WorkspaceSnapshot.withCurrent { parent, _ in
                    try WorkspaceDirectory(fd: parent).writeDirect(
                        Data(String(code).utf8),
                        to: "optimizer-exit",
                        append: false,
                        limit: 32,
                        mode: 0o666,
                        requireSingleLink: true
                    )
                }
            }
            FileHandle.standardOutput.write(Data(out))
            FileHandle.standardError.write(Data(err))
            return Int32(UInt8(truncatingIfNeeded: code))
        }
    #endif
}
