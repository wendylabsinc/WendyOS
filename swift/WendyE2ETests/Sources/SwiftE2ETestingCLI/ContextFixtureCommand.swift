import ArgumentParser
import WendyE2ETesting

struct ContextFixtureCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_context-fixture",
        shouldDisplay: false
    )
    mutating func run() async throws {
        #if os(macOS) || os(Linux)
            try await runContextFixtureHost()
        #else
            throw ValidationError("The context fixture requires a qualified POSIX CLI host.")
        #endif
    }
}
