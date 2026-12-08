import ArgumentParser
import Foundation
import WendyE2ETesting

struct ManagedPortCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "managed-port",
        abstract: "Select a free HTTP port on the managed Linux host."
    )
    @Argument(help: "Ports already allocated to this fixture.") var excluded: [Int] = []

    func run() throws {
        #if os(Linux)
            let selection = try ManagedHTTPPort.select(excluding: Set(excluded))
            try FileHandle.standardError.write(contentsOf: Data((selection.diagnostic + "\n").utf8))
            print(selection.port)
        #else
            throw ValidationError("Managed HTTP port selection requires Linux TCP settings")
        #endif
    }
}
