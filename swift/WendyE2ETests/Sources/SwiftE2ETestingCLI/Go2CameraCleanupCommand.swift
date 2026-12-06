import ArgumentParser

struct Go2CameraCleanupCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-camera-cleanup",
        abstract: "Remove only the uniquely labeled Go2 replay camera node.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Unique label assigned to this replay's camera node.")
    var label: String

    mutating func run() async throws {
        _ = try await Go2ReplayAdmissionCommand.admitCurrentHost()
        try Go2ReplayCameraCleanup.cleanup(
            label: label,
            operations: try Go2ReplayCameraCleanup.systemOperations()
        )
    }
}
