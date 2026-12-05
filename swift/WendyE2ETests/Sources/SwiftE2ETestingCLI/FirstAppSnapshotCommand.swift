import ArgumentParser
import WendyE2EWorkspace

struct FirstAppSnapshotCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_first-app-snapshot",
        shouldDisplay: false
    )

    func run() throws {
        #if os(macOS) || os(Linux)
            print(try WorkspaceSnapshot.current(), terminator: "")
        #else
            throw ValidationError("Workspace snapshot requires a POSIX CLI host")
        #endif
    }
}
