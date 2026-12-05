import ArgumentParser
import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if os(macOS) || os(Linux)
    import Subprocess
    #if canImport(System)
        import System
    #else
        import SystemPackage
    #endif
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif
#endif

struct ResourceFilesCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_resource-files",
        shouldDisplay: false
    )
    @Argument(parsing: .captureForPassthrough) var arguments: [String] = []

    func run() async throws {
        #if os(macOS) || os(Linux)
            if arguments == ["--capability"] {
                print("resource-files-v1")
                return
            }
            if arguments == ["--remove-capability"] {
                _ = try WendyE2ESession.processRunnerPath()
                print("resource-remove-v1")
                return
            }
            if arguments == ["--attached-capability"] {
                _ = try WendyE2ESession.processRunnerPath()
                print("resource-attached-v1")
                return
            }
            if arguments.first == "attached" {
                guard arguments.count >= 9,
                    let step = ResourceAttachedCommand.Step(rawValue: arguments[7]),
                    UUID(uuidString: arguments[8])?.uuidString.lowercased() == arguments[8]
                else { throw ValidationError("Invalid resource run or operation ID") }
                let project = try ResourceProjectFiles(
                    name: arguments[1],
                    app: arguments[2],
                    selector: arguments[3],
                    token: arguments[4],
                    repository: arguments[5]
                )
                let directory = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
                    .appendingPathComponent(arguments[2]).appendingPathComponent(
                        "run-" + arguments[8]
                    )
                let addresses = try JSONDecoder().decode(
                    [String].self,
                    from: Data(arguments[6].utf8)
                )
                try await ResourceAttachedCommand(
                    directory: directory,
                    selector: arguments[3],
                    project: project,
                    addresses: addresses,
                    operation: Array(arguments[1...4]) + addresses + [arguments[8]]
                )
                .perform(step, binding: Array(arguments.dropFirst(9)))
                return
            }
            let removing = arguments.first == "remove"
            guard let first = arguments.first,
                let action = ResourceProjectFiles.Action(rawValue: removing ? "authorize" : first),
                arguments.count == (removing ? 8 : (action == .target ? 6 : 7))
            else {
                throw ValidationError(
                    "Expected action, fixture, app, selector, owner, repository and selected addresses"
                )
            }
            let expected =
                try action == .target
                ? nil : JSONDecoder().decode([String].self, from: Data(arguments[6].utf8))
            let project = try ResourceProjectFiles(
                name: arguments[1],
                app: arguments[2],
                selector: arguments[3],
                token: arguments[4],
                repository: arguments[5]
            )
            if removing {
                let nonce = arguments[7]
                guard UUID(uuidString: nonce)?.uuidString.lowercased() == nonce else {
                    throw ValidationError("Expected a removal operation ID")
                }
                guard try project.perform(.authorize, expectedAddresses: expected) == "owned" else {
                    throw ValidationError("Missing resource project ownership for removal")
                }
                try await remove(
                    project: project,
                    expected: expected,
                    app: arguments[2],
                    selector: arguments[3],
                    nonce: nonce
                )
            } else {
                print(try project.perform(action, expectedAddresses: expected))
            }
        #else
            throw ValidationError("Resource project files require a POSIX CLI host")
        #endif
    }

    #if os(macOS) || os(Linux)
        private func remove(
            project: ResourceProjectFiles,
            expected: [String]?,
            app: String,
            selector: String,
            nonce: String
        ) async throws {
            let arguments = [
                "--json", "--device", selector, "device", "apps", "remove", app, "--force",
                "--cleanup",
            ]
            let runner = try WendyE2ESession.processRunnerPath()
            let directory = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
                .appendingPathComponent(app).appendingPathComponent("remove-" + nonce)
            guard mkdir(directory.path, 0o700) == 0 else {
                throw ValidationError("Cannot acquire a fresh removal receipt directory")
            }
            // The one-shot supervisor publishes exit only after reaping the original group.
            // Keep this receipt inside the owned project until the scenario releases it.
            let request = WendyOwnedCommand(
                arguments: [
                    "/bin/sh", "-c", #"exec "$@""#, "remove", "/usr/bin/env",
                    "WENDY_RUN_NO_CLOUD_FALLBACK=1", "NO_COLOR=1", "wendy",
                ] + arguments,
                timeoutSeconds: 30
            )
            let input = try JSONEncoder().encode(request)
            guard try project.perform(.authorize, expectedAddresses: expected) == "owned" else {
                throw ValidationError("Resource ownership changed before spawning Wendy")
            }
            let result = try await Subprocess.run(
                .path(FilePath(runner)),
                arguments: Arguments([directory.path]),
                input: .array(Array(input)),
                output: BytesOutput.bytes(limit: .max),
                error: BytesOutput.bytes(limit: .max)
            )
            FileHandle.standardOutput.write(Data(result.standardOutput))
            FileHandle.standardError.write(Data(result.standardError))
            guard result.terminationStatus.isSuccess else {
                throw WendyOwnedProcessError.supervisionFailed
            }
            let exit = try JSONDecoder().decode(
                WendyOwnedExit.self,
                from: Data(contentsOf: directory.appendingPathComponent("exit"))
            )
            let success = exit.code == 0 && exit.signal == 0 && !exit.timedOut
            if !success {
                let reason =
                    exit.timedOut
                    ? "timed out after 30 seconds"
                    : (exit.signal != 0 ? "signal \(exit.signal)" : "exit \(exit.code)")
                FileHandle.standardError.write(Data("\nwendy device apps remove: \(reason)\n".utf8))
            }
            // Only the target supervisor's finished and drained group reaches this record.
            FileHandle.standardError.write(Data("\nresource-remove-\(nonce)=complete\n".utf8))
            if !success { throw ExitCode.failure }
        }
    #endif
}
