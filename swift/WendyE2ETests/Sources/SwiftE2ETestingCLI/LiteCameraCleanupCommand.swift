import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#endif

struct LiteCameraCleanupCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "lite-camera-cleanup",
        abstract: "Remove only this invocation's uniquely labeled Lite camera node.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Unique label assigned to this invocation's camera node.")
    var label: String

    func run() throws {
        #if os(Linux)
            let isLinux = true
            let effectiveUser = Glibc.geteuid()
        #else
            let isLinux = false
            let effectiveUser: UInt32 = .max
        #endif
        guard
            Self.isAuthorized(
                environment: ProcessInfo.processInfo.environment,
                isLinux: isLinux,
                effectiveUser: effectiveUser
            )
        else {
            FileHandle.standardError.write(
                Data("lite-camera-cleanup: requires the disposable hosted Linux runner\n".utf8)
            )
            throw ExitCode(2)
        }

        try LoopbackCameraCleanup.cleanup(
            label: label,
            policy: LoopbackCameraCleanup.lite,
            operations: try LoopbackCameraCleanup.systemOperations()
        )
    }

    static func isAuthorized(
        environment: [String: String],
        isLinux: Bool,
        effectiveUser: UInt32
    ) -> Bool {
        environment["GITHUB_ACTIONS"] == "true"
            && environment["RUNNER_ENVIRONMENT"] == "github-hosted"
            && isLinux
            && effectiveUser == 0
    }
}
