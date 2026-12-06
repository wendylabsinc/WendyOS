import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2ReplayAdmissionCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-replay-admission",
        abstract: "Confirm the current host is the explicitly identified disposable Go2 replay VM.",
        shouldDisplay: false
    )

    mutating func run() async throws {
        let result = try await Self.admitCurrentHost()

        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        var data = try encoder.encode(result)
        data.append(0x0a)
        FileHandle.standardOutput.write(data)
    }

    static func admitCurrentHost() async throws -> Go2ReplayAdmission.Result {
        #if os(Linux)
            let platform = "linux"
            let effectiveUID = Int(Glibc.geteuid())
        #elseif os(macOS)
            let platform = "macOS"
            let effectiveUID = Int(Darwin.geteuid())
        #else
            let platform = "unsupported"
            let effectiveUID = -1
        #endif

        let environment = ProcessInfo.processInfo.environment
        return try await Go2ReplayAdmission.admit(
            platform: platform,
            effectiveUID: effectiveUID,
            environment: environment,
            readFile: { try String(contentsOfFile: $0, encoding: .utf8) },
            probe: { arguments, timeoutSeconds in
                let command = try await WendyE2ESession.with(.current) { session in
                    try await session.run(
                        executable: "systemd-detect-virt",
                        arguments: arguments,
                        timeoutSeconds: timeoutSeconds
                    )
                }
                return Go2ReplayAdmission.ProbeResult(
                    exitCode: command.status.exitCode.map(Int32.init),
                    stdout: command.stdout,
                    timedOut: command.timedOut
                )
            }
        )
    }
}
