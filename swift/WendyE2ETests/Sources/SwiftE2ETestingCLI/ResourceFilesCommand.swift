import ArgumentParser
import Foundation
import WendyE2EWorkspace

struct ResourceFilesCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_resource-files",
        shouldDisplay: false
    )
    @Argument(parsing: .captureForPassthrough) var arguments: [String] = []

    func run() throws {
        #if os(macOS) || os(Linux)
            if arguments == ["--capability"] {
                print("resource-files-v1")
                return
            }
            guard let first = arguments.first,
                let action = ResourceProjectFiles.Action(rawValue: first),
                arguments.count == (action == .target ? 6 : 7)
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
            print(try project.perform(action, expectedAddresses: expected))
        #else
            throw ValidationError("Resource project files require a POSIX CLI host")
        #endif
    }
}
