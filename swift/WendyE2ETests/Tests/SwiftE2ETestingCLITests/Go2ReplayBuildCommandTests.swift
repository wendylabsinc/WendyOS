import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2ReplayBuildCommandTests {
    @Test
    func `builds each replay variant and returns exact source and binary hashes`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let recorder = CommandRecorder()

        let evidence = try await Go2ReplayBuild.prepare(
            repository: fixture.repository,
            output: fixture.output,
            processDirectory: fixture.repository,
            runCommand: { arguments, timeout, log in
                await recorder.append(arguments, timeout: timeout)
                try fixture.run(arguments, writingLog: log)
                return 0
            }
        )

        let commands = await recorder.commands
        #expect(commands.count == 7)
        #expect(commands.prefix(2).map(\.timeout) == [30, 30])
        #expect(commands.dropFirst(2).allSatisfy { $0.timeout == 600 })
        #expect(commands.dropFirst(2).allSatisfy { $0.arguments.first == "env" })
        #expect(evidence.replaySourceCommit == String(repeating: "a", count: 40))
        #expect(
            evidence.mutations.map(\.name) == ["old-cdr", "wrong-format", "empty-camera-label"]
        )
        #expect(evidence.binarySHA256.count == 5)
        #expect(evidence.sourceHashes.count == Set(Go2ReplayBuild.sourcePaths).count + 4)
        #expect(
            evidence.binarySHA256["normal.test"]
                == (try Go2RecordingArchiveContract.sha256(Data("binary normal.test".utf8)))
        )
        #expect(
            evidence.sourceHashes["go/internal/agent/ros2camera/frame.go"]
                == (try Go2RecordingArchiveContract.sha256(
                    Data("before\nreturn decodeGo2Frame(payload)\nafter\n".utf8)
                ))
        )
        #expect(
            FileManager.default.fileExists(
                atPath: fixture.output.appendingPathComponent("empty-camera-label.json").path
            )
        )
    }

    @Test
    func `refuses a dirty checkout before compiling or staging mutations`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let recorder = CommandRecorder()

        await #expect(throws: (any Error).self) {
            try await Go2ReplayBuild.prepare(
                repository: fixture.repository,
                output: fixture.output,
                processDirectory: fixture.repository,
                runCommand: { arguments, timeout, log in
                    await recorder.append(arguments, timeout: timeout)
                    let output =
                        arguments.first == "git" && arguments.dropFirst().first == "status"
                        ? " M changed.go" : "\(String(repeating: "a", count: 40))\n"
                    try Data(output.utf8).write(to: log)
                    return 0
                }
            )
        }

        #expect(
            await recorder.commands.map(\.arguments) == [
                [
                    "git", "status", "--porcelain", "--untracked-files=all",
                ]
            ]
        )
        #expect(
            try FileManager.default.contentsOfDirectory(atPath: fixture.output.path)
                == ["build-command-01.log"]
        )
    }

    @Test
    func `refuses a linked output directory before running commands`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let realOutput = fixture.repository.deletingLastPathComponent()
            .appendingPathComponent("real-output", isDirectory: true)
        try FileManager.default.createDirectory(at: realOutput, withIntermediateDirectories: false)
        let linkedOutput = fixture.repository.deletingLastPathComponent()
            .appendingPathComponent("linked-output", isDirectory: true)
        try FileManager.default.createSymbolicLink(at: linkedOutput, withDestinationURL: realOutput)
        let recorder = CommandRecorder()

        await #expect(throws: (any Error).self) {
            try await Go2ReplayBuild.prepare(
                repository: fixture.repository,
                output: linkedOutput,
                processDirectory: fixture.repository,
                runCommand: { arguments, timeout, _ in
                    await recorder.append(arguments, timeout: timeout)
                    return 0
                }
            )
        }

        #expect(await recorder.commands.isEmpty)
        #expect(try FileManager.default.contentsOfDirectory(atPath: realOutput.path).isEmpty)
    }

    @Test
    func `refuses a repository other than the command working directory`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let recorder = CommandRecorder()

        await #expect(throws: (any Error).self) {
            try await Go2ReplayBuild.prepare(
                repository: fixture.repository,
                output: fixture.output,
                processDirectory: URL(
                    fileURLWithPath: FileManager.default.currentDirectoryPath,
                    isDirectory: true
                ),
                runCommand: { arguments, timeout, _ in
                    await recorder.append(arguments, timeout: timeout)
                    return 0
                }
            )
        }

        #expect(await recorder.commands.isEmpty)
        #expect(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path).isEmpty)
    }

    private actor CommandRecorder {
        struct Entry: Sendable {
            let arguments: [String]
            let timeout: Int
        }

        private(set) var commands: [Entry] = []

        func append(_ arguments: [String], timeout: Int) {
            commands.append(Entry(arguments: arguments, timeout: timeout))
        }
    }

    private struct Fixture {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("go2-replay-build-\(UUID().uuidString)", isDirectory: true)
        var repository: URL { root.appendingPathComponent("repository", isDirectory: true) }
        var output: URL { root.appendingPathComponent("output", isDirectory: true) }

        init() throws {
            try FileManager.default.createDirectory(
                at: repository,
                withIntermediateDirectories: true
            )
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
        }

        func writeSources() throws {
            let mutations = [
                "go/internal/agent/ros2camera/frame.go":
                    "before\nreturn decodeGo2Frame(payload)\nafter\n",
                "go/internal/agent/ros2camera/writer_linux.go":
                    "before\nreturn v4l2PixFmtH264, nil\nafter\n",
                "go/internal/shared/appconfig/annotation.go":
                    "before\nvalue = \"enabled=true\"\nafter\n",
                "go/internal/agent/containerd/helpers.go":
                    "before\nv = \"present=true\"\nafter\n",
            ]
            for path in Set(Go2ReplayBuild.sourcePaths).union(mutations.keys) {
                let file = repository.appendingPathComponent(path)
                try FileManager.default.createDirectory(
                    at: file.deletingLastPathComponent(),
                    withIntermediateDirectories: true
                )
                try Data((mutations[path] ?? "fixture source: \(path)\n").utf8).write(to: file)
            }
        }

        func run(_ arguments: [String], writingLog log: URL) throws {
            if arguments.first == "git", arguments.dropFirst().first == "status" {
                try Data().write(to: log)
                return
            }
            if arguments.first == "git", arguments.dropFirst().first == "rev-parse" {
                try Data((String(repeating: "a", count: 40) + "\n").utf8).write(to: log)
                return
            }
            guard let outputIndex = arguments.firstIndex(of: "-o"),
                arguments.indices.contains(outputIndex + 1)
            else {
                throw NSError(domain: "Go2ReplayBuildCommandTests", code: 1)
            }
            let binary = URL(fileURLWithPath: arguments[outputIndex + 1])
            try Data("binary \(binary.lastPathComponent)".utf8).write(to: binary)
            try Data().write(to: log)
        }

        func remove() {
            try? FileManager.default.removeItem(at: root)
        }
    }
}
