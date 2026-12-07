import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2OwnedCommandTests {
    @Test
    func `captures merged output and preserves the command exit status`() async throws {
        let directory = try makeTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let log = directory.appendingPathComponent("command.log")

        let status = try await Go2OwnedCommand.execute(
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
    func `passes the requested isolated environment and permits the replay deadline`() async throws
    {
        let directory = try makeTemporaryDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let log = directory.appendingPathComponent("command.log")

        let status = try await Go2OwnedCommand.execute(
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
        let delayed = directory.appendingPathComponent("late.txt")
        let script = "printf started; (sleep 2; printf late > '\(delayed.path)') & wait"

        let status = try await Go2OwnedCommand.execute(
            command: ["/bin/sh", "-c", script],
            timeoutSeconds: 1,
            log: log
        )

        #expect(status == 124)
        #expect(try String(contentsOf: log, encoding: .utf8) == "started")
        try await Task.sleep(for: .seconds(2.2))
        #expect(!FileManager.default.fileExists(atPath: delayed.path))
    }

    private func makeTemporaryDirectory() throws -> URL {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("go2-owned-command-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(
            at: directory,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        return directory
    }
}
