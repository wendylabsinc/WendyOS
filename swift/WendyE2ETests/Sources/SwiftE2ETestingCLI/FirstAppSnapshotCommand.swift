import ArgumentParser
import WendyE2EWorkspace

struct FirstAppSnapshotCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_first-app-snapshot",
        shouldDisplay: false
    )

    @Flag(help: .hidden) var capability = false

    func run() throws {
        #if os(macOS) || os(Linux)
            if capability {
                print("first-app-snapshot-v1")
                return
            }
            print(try WorkspaceSnapshot.current(), terminator: "")
        #else
            throw ValidationError("Workspace snapshot requires a POSIX CLI host")
        #endif
    }
}
