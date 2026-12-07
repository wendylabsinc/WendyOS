import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2RecordedReplayRunTests {
    @Test
    func `removes only regular test binaries and leaves other output intact`() throws {
        let directory = try makeDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let binary = directory.appendingPathComponent("capture.test")
        let receipt = directory.appendingPathComponent("evidence.json")
        try Data([1, 2, 3]).write(to: binary)
        try Data([4, 5, 6]).write(to: receipt)

        try Go2RecordedReplayRun.removeTestBinaries(from: directory)

        #expect(!FileManager.default.fileExists(atPath: binary.path))
        #expect(try Data(contentsOf: receipt) == Data([4, 5, 6]))
    }

    @Test
    func `preflights all test outputs before removing any binary`() throws {
        let directory = try makeDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let binary = directory.appendingPathComponent("capture.test")
        let link = directory.appendingPathComponent("unexpected.test")
        try Data([1]).write(to: binary)
        try FileManager.default.createSymbolicLink(
            atPath: link.path,
            withDestinationPath: "missing"
        )

        #expect(throws: (any Error).self) {
            try Go2RecordedReplayRun.removeTestBinaries(from: directory)
        }

        #expect(FileManager.default.fileExists(atPath: binary.path))
        #expect(try FileManager.default.destinationOfSymbolicLink(atPath: link.path) == "missing")
    }

    @Test
    func `requires private output before writing evidence`() throws {
        let directory = try makeDirectory(mode: 0o700)
        defer { try? FileManager.default.removeItem(at: directory) }
        try Go2RecordedReplayRun.requirePrivateOutput(directory)

        let publicDirectory = try makeDirectory(mode: 0o755)
        defer { try? FileManager.default.removeItem(at: publicDirectory) }
        #expect(throws: (any Error).self) {
            try Go2RecordedReplayRun.requirePrivateOutput(publicDirectory)
        }
    }

    @Test
    func `accepts only a new run directory directly under the prepared replay`() throws {
        let parent = try makeDirectory()
        defer { try? FileManager.default.removeItem(at: parent) }
        let prepared = parent.appendingPathComponent("prepared", isDirectory: true)
        try FileManager.default.createDirectory(
            at: prepared,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        let output = prepared.appendingPathComponent(
            "run-\(String(repeating: "a", count: 32))",
            isDirectory: true
        )

        #expect(try Go2RecordedReplayRun.outputURL(under: prepared, requested: output) == output)
        #expect(!FileManager.default.fileExists(atPath: output.path))
        #expect(
            try Go2RecordedReplayRun.outputURL(under: prepared, requested: nil).lastPathComponent
                .range(of: #"^run-[a-f0-9]{32}$"#, options: .regularExpression) != nil
        )

        let outside = parent.appendingPathComponent("run-\(String(repeating: "b", count: 32))")
        #expect(throws: (any Error).self) {
            try Go2RecordedReplayRun.outputURL(under: prepared, requested: outside)
        }

        try FileManager.default.createSymbolicLink(at: output, withDestinationURL: parent)
        #expect(throws: (any Error).self) {
            try Go2RecordedReplayRun.outputURL(under: prepared, requested: output)
        }
    }

    @Test
    func `evidence keeps the established disk schema and physical acceptance boundary`() throws {
        let evidence = Go2RecordedReplayRun.Evidence(
            recordingSHA256: String(repeating: "a", count: 64),
            planSHA256: String(repeating: "b", count: 64),
            replayManifestSHA256: String(repeating: "c", count: 64)
        )
        let data = try JSONEncoder().encode(evidence)
        let object = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])

        #expect(object["physical_acceptance"] as? String == "not_run")
        #expect(object["recording_sha256"] as? String == String(repeating: "a", count: 64))
        #expect(object["plan_sha256"] as? String == String(repeating: "b", count: 64))
        #expect(object["replay_manifest_sha256"] as? String == String(repeating: "c", count: 64))
        #expect(object["replay_passed"] as? Bool == false)
        #expect(object["cases"] as? [String: Any] != nil)
        #expect(object["cleanup"] as? String == "not_run")
        #expect(object["physicalAcceptance"] == nil)
    }

    private func makeDirectory(mode: Int = 0o700) throws -> URL {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("go2-replay-run-tests-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(
            at: directory,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: mode]
        )
        return directory
    }
}
