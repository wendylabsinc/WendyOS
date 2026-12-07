import Foundation
import Testing

@testable import SwiftE2ETestingCLI

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

@Suite
struct OwnedCommandTests {
    @Test
    func `captures merged output and preserves the command exit status`() async throws {
        let directory = try makeTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let log = directory.appendingPathComponent("command.log")

        let status = try await OwnedCommand.execute(
            command: ["/bin/sh", "-c", "printf out; printf err >&2; exit 7"],
            timeoutSeconds: 10,
            log: log
        )

        #expect(status == 7)
        #expect(try String(contentsOf: log, encoding: .utf8) == "outerr")
        let attributes = try FileManager.default.attributesOfItem(atPath: log.path)
        #expect((attributes[.posixPermissions] as? NSNumber)?.intValue == 0o600)
    }

    @Test
    func `maps launch failures to 125 while preserving a child's 126`() async throws {
        let directory = try makeTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let missingLog = directory.appendingPathComponent("missing.log")
        let childLog = directory.appendingPathComponent("child.log")

        let missingStatus = try await OwnedCommand.execute(
            command: ["/definitely/missing/wendy-test-command"],
            timeoutSeconds: 10,
            log: missingLog
        )
        let childStatus = try await OwnedCommand.execute(
            command: ["/bin/sh", "-c", "exit 126"],
            timeoutSeconds: 10,
            log: childLog
        )

        #expect(missingStatus == 125)
        #expect(childStatus == 126)
        #expect(try String(contentsOf: missingLog, encoding: .utf8).isEmpty)
        #expect(try String(contentsOf: childLog, encoding: .utf8).isEmpty)
    }

    @Test
    func `passes the requested isolated environment and permits the replay deadline`() async throws
    {
        let directory = try makeTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let log = directory.appendingPathComponent("command.log")

        let status = try await OwnedCommand.execute(
            command: ["/usr/bin/env"],
            timeoutSeconds: 601,
            log: log,
            environment: ["WENDY_GO2_VM_BOOT_ID": "reviewed-boot"],
            maximumTimeoutSeconds: Go2RecordedReplaySupervisor.runTimeoutSeconds
        )

        #expect(status == 0)
        #expect(
            try String(contentsOf: log, encoding: .utf8) == "WENDY_GO2_VM_BOOT_ID=reviewed-boot\n"
        )
    }

    @Test
    func `timeout returns 124 and removes delayed descendant output`() async throws {
        let directory = try makeTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let log = directory.appendingPathComponent("command.log")
        let descendantPID = directory.appendingPathComponent("descendant.pid")
        let delayed = directory.appendingPathComponent("late.txt")
        let script =
            "printf started; (sleep 5; printf late > '\(delayed.path)') & "
            + "printf '%s' \"$!\" > '\(descendantPID.path)'; wait"

        let status = try await OwnedCommand.execute(
            command: ["/bin/sh", "-c", script],
            timeoutSeconds: 2,
            log: log,
            timeoutMessage: "Media fixture exceeded its 2-second wall deadline"
        )

        #expect(status == 124)
        #expect(
            try String(contentsOf: log, encoding: .utf8)
                == "startedMedia fixture exceeded its 2-second wall deadline\n"
        )
        let pidContents = try String(contentsOf: descendantPID, encoding: .utf8)
        let pid = try #require(Int32(pidContents))
        #expect(kill(pid, 0) == -1)
        #expect(errno == ESRCH)
        try await Task.sleep(for: .seconds(2.2))
        #expect(!FileManager.default.fileExists(atPath: delayed.path))
    }

    private func makeTemporaryDirectory() throws -> URL {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("owned-command-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(
            at: directory,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        return directory
    }
}
