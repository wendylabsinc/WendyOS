import ArgumentParser
import Foundation
import WendyE2ETesting

struct HostSensorLoopbackCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "_host-sensor-loopback",
        shouldDisplay: false
    )

    @Option(name: .long) var wendy: String
    @Option(name: .long) var device: String
    @Option(name: .long) var scope: String
    @Option(name: .long) var script: String

    mutating func run() async throws {
        let contents: String
        do {
            contents = try String(contentsOfFile: script, encoding: .utf8)
        } catch {
            FileHandle.standardOutput.write(
                Data("FAIL: cannot read host loopback check: \(error)\n".utf8)
            )
            throw ExitCode.failure
        }

        let outcome = await HostSensorLoopbackCheck.run(
            wendy: wendy,
            device: device,
            scope: scope,
            script: contents
        )
        FileHandle.standardOutput.write(Data(outcome.output.utf8))
        if outcome.exitCode != 0 { throw ExitCode(outcome.exitCode) }
    }
}

struct HostSensorLoopbackOutcome: Sendable {
    let exitCode: Int32
    let output: String
}

enum HostSensorLoopbackCheck {
    static let timeoutSeconds = 60

    static func run(
        wendy: String,
        device: String,
        scope: String,
        script: String,
        timeoutSeconds: Int = Self.timeoutSeconds,
        environment: [String: String]? = nil
    ) async -> HostSensorLoopbackOutcome {
        guard scope == "video" || scope == "video-audio" else {
            return HostSensorLoopbackOutcome(
                exitCode: 2,
                output: "FAIL: expected Wendy binary, device selector, and loopback scope\n"
            )
        }

        do {
            let result = try await WendyE2ESession.with(.current) { session in
                try await session.run(
                    executable: wendy,
                    arguments: [
                        "device", "shell", "--device", device, "--", "sh", "-c", script,
                        "--", scope,
                    ],
                    environment: environment,
                    timeoutSeconds: timeoutSeconds,
                    recording: .privateCommand
                )
            }
            var standardError = result.stderr
            if result.timedOut {
                let supervisorTimeout = "E2E command timed out after \(timeoutSeconds) seconds\n"
                if standardError.hasSuffix(supervisorTimeout) {
                    standardError.removeLast(supervisorTimeout.count)
                }
            }
            var output = result.stdout + standardError
            if result.timedOut {
                output += "FAIL: device host loopback check exceeded \(timeoutSeconds)s\n"
                return HostSensorLoopbackOutcome(exitCode: 1, output: output)
            }
            guard result.status.isSuccess else {
                return HostSensorLoopbackOutcome(exitCode: 1, output: output)
            }
            let verdict = "PASS: host sensor loopback support (\(scope))"
            guard output.split(whereSeparator: \.isNewline).contains(Substring(verdict))
            else {
                output += "FAIL: host shell returned without a successful loopback verdict\n"
                return HostSensorLoopbackOutcome(exitCode: 1, output: output)
            }
            return HostSensorLoopbackOutcome(exitCode: 0, output: output)
        } catch {
            return HostSensorLoopbackOutcome(
                exitCode: 1,
                output: "FAIL: cannot start authenticated device shell: \(error)\n"
            )
        }
    }
}
