import Crypto
import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct V4L2ModuleProvenanceTests {
    @Test
    func `accepts the pinned repositories and only the release marker removal`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }

        let report = try V4L2ModuleProvenance.validate(
            source: fixture.source,
            builder: fixture.builder,
            pins: fixture.pins
        )
        #expect(report["source"] as? String == fixture.source.path)
        #expect(
            report["patches"] as? [String]
                == fixture.patchPaths.map { fixture.builder.appending(path: $0).path }
        )

        try FileManager.default.removeItem(at: fixture.source.appending(path: ".gitversion"))
        _ = try V4L2ModuleProvenance.validate(
            source: fixture.source,
            builder: fixture.builder,
            pins: fixture.pins
        )

        try Data("changed source\n".utf8).write(
            to: fixture.source.appending(path: "v4l2loopback.c")
        )
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.validate(
                source: fixture.source,
                builder: fixture.builder,
                pins: fixture.pins
            )
        }
    }

    @Test
    func `rejects changed revisions and unowned file types`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }

        try Data("different patch\n".utf8).write(
            to: fixture.builder.appending(path: fixture.patchPaths[0])
        )
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.validate(
                source: fixture.source,
                builder: fixture.builder,
                pins: fixture.pins
            )
        }

        try FileManager.default.removeItem(
            at: fixture.builder.appending(path: fixture.patchPaths[0])
        )
        try FileManager.default.createSymbolicLink(
            at: fixture.builder.appending(path: fixture.patchPaths[0]),
            withDestinationURL: fixture.source.appending(path: "v4l2loopback.c")
        )
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.validate(
                source: fixture.source,
                builder: fixture.builder,
                pins: fixture.pins
            )
        }
    }

    @Test
    func `checks every digest and exact patch selection order`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }

        for field in ["source", "recipe", "freshPatch", "patch"] {
            let wrongHash = fixture.pins.replacingHash(
                field,
                with: String(repeating: "0", count: 64)
            )
            #expect(throws: (any Error).self) {
                try V4L2ModuleProvenance.validate(
                    source: fixture.source,
                    builder: fixture.builder,
                    pins: wrongHash
                )
            }
        }

        let recipe = fixture.builder.appending(path: V4L2ModuleProvenance.recipeRelativePath)
        let original = try String(contentsOf: recipe, encoding: .utf8)
        let reversed =
            original
            .replacingOccurrences(
                of: fixture.patchPaths[0].split(separator: "/").last!.description,
                with: "TEMP.patch"
            )
            .replacingOccurrences(
                of: fixture.patchPaths[1].split(separator: "/").last!.description,
                with: fixture.patchPaths[0].split(separator: "/").last!.description
            )
            .replacingOccurrences(
                of: "TEMP.patch",
                with: fixture.patchPaths[1].split(separator: "/").last!.description
            )
        try reversed.write(to: recipe, atomically: true, encoding: .utf8)
        let newBuilderRevision = try Fixture.commit(fixture.builder)
        let reversedPins = V4L2ModuleProvenance.Pins(
            upstreamRevision: fixture.pins.upstreamRevision,
            builderRevision: newBuilderRevision,
            sourceSHA256: fixture.pins.sourceSHA256,
            patchedSourceSHA256: fixture.pins.patchedSourceSHA256,
            recipeSHA256: sha256Data(try Data(contentsOf: recipe)),
            freshPatchSHA256: fixture.pins.freshPatchSHA256,
            patchSHA256: fixture.pins.patchSHA256
        )
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.validate(
                source: fixture.source,
                builder: fixture.builder,
                pins: reversedPins
            )
        }
    }

    @Test
    func `rejects local self hosted and unowned output queue invocations before setup`() throws {
        let repository = try Fixture.repositoryRoot()
        let script = repository.appending(path: ".github/scripts/test-v4l2-output-queue-module.sh")
        for (actions, environment, owned) in [
            ("false", "github-hosted", "1"),
            ("true", "self-hosted", "1"),
            ("true", "github-hosted", "0"),
        ] {
            let result = try run(
                executable: URL(fileURLWithPath: "/bin/bash"),
                arguments: [script.path],
                workingDirectory: repository,
                environment: [
                    "GITHUB_ACTIONS": actions,
                    "RUNNER_ENVIRONMENT": environment,
                    "WENDY_LOOPBACK_JOB_OWNED": owned,
                ]
            )
            #expect(result.status == 2)
            #expect(
                String(decoding: result.stderr, as: UTF8.self).contains(
                    "requires the disposable hosted media job"
                )
            )
        }
    }

    private struct Fixture {
        let root: URL
        let source: URL
        let builder: URL
        let patchPaths = V4L2ModuleProvenance.patchRelativePaths
        let pins: V4L2ModuleProvenance.Pins

        init() throws {
            root = FileManager.default.temporaryDirectory.appending(
                path: "v4l2-provenance-\(UUID().uuidString)"
            )
            source = root.appending(path: "source")
            builder = root.appending(path: "builder")
            try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
            try FileManager.default.createDirectory(at: builder, withIntermediateDirectories: true)
            try Self.initialize(source)
            try Self.initialize(builder)

            try "synthetic source\n".write(
                to: source.appending(path: "v4l2loopback.c"),
                atomically: true,
                encoding: .utf8
            )
            try "synthetic version\n".write(
                to: source.appending(path: ".gitversion"),
                atomically: true,
                encoding: .utf8
            )
            let upstream = try Self.commit(source)

            let recipe = builder.appending(path: V4L2ModuleProvenance.recipeRelativePath)
            try FileManager.default.createDirectory(
                at: recipe.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try
                "SRCREV = \"\(upstream)\"\nSRC_URI = \"\(patchPaths.map { "file://\(URL(fileURLWithPath: $0).lastPathComponent)" }.joined(separator: " "))\"\n"
                .write(to: recipe, atomically: true, encoding: .utf8)
            for path in patchPaths {
                let file = builder.appending(path: path)
                try FileManager.default.createDirectory(
                    at: file.deletingLastPathComponent(),
                    withIntermediateDirectories: true
                )
                try "synthetic patch \(URL(fileURLWithPath: path).lastPathComponent)\n"
                    .write(to: file, atomically: true, encoding: .utf8)
            }
            let builderRevision = try Self.commit(builder)
            pins = V4L2ModuleProvenance.Pins(
                upstreamRevision: upstream,
                builderRevision: builderRevision,
                sourceSHA256: sha256Data(
                    try Data(contentsOf: source.appending(path: "v4l2loopback.c"))
                ),
                patchedSourceSHA256: String(repeating: "a", count: 64),
                recipeSHA256: sha256Data(try Data(contentsOf: recipe)),
                freshPatchSHA256: sha256Data(
                    try Data(contentsOf: builder.appending(path: patchPaths[1]))
                ),
                patchSHA256: sha256Data(
                    try Data(contentsOf: builder.appending(path: patchPaths[0]))
                )
            )
        }

        static func repositoryRoot() throws -> URL {
            let process = Process()
            process.executableURL = URL(fileURLWithPath: "/usr/bin/env")
            process.arguments = ["git", "rev-parse", "--show-toplevel"]
            process.standardError = FileHandle.nullDevice
            let output = Pipe()
            process.standardOutput = output
            try process.run()
            let bytes = output.fileHandleForReading.readDataToEndOfFile()
            process.waitUntilExit()
            guard process.terminationStatus == 0, let path = String(data: bytes, encoding: .utf8)
            else {
                throw V4L2ModuleProvenance.Failure("cannot locate repository root")
            }
            return URL(fileURLWithPath: path.trimmingCharacters(in: .whitespacesAndNewlines))
        }

        static func commit(_ repository: URL) throws -> String {
            let added = try run(
                executable: URL(fileURLWithPath: "/usr/bin/env"),
                arguments: ["git", "-C", repository.path, "add", "-A"]
            )
            guard added.status == 0 else {
                throw V4L2ModuleProvenance.Failure("cannot stage fixture repository")
            }
            let committed = try run(
                executable: URL(fileURLWithPath: "/usr/bin/env"),
                arguments: [
                    "git", "-C", repository.path, "-c", "user.name=Fixture", "-c",
                    "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit",
                    "-qm", "fixture",
                ],
                environment: [
                    "GIT_AUTHOR_NAME": "Fixture", "GIT_AUTHOR_EMAIL": "fixture@example.invalid",
                    "GIT_COMMITTER_NAME": "Fixture",
                    "GIT_COMMITTER_EMAIL": "fixture@example.invalid",
                ]
            )
            guard committed.status == 0 else {
                throw V4L2ModuleProvenance.Failure("cannot commit fixture repository")
            }
            let result = try run(
                executable: URL(fileURLWithPath: "/usr/bin/env"),
                arguments: ["git", "-C", repository.path, "rev-parse", "HEAD"]
            )
            guard result.status == 0 else {
                throw V4L2ModuleProvenance.Failure("cannot read fixture commit")
            }
            return String(decoding: result.stdout, as: UTF8.self).trimmingCharacters(
                in: .whitespacesAndNewlines
            )
        }

        func remove() { try? FileManager.default.removeItem(at: root) }

        private static func initialize(_ repository: URL) throws {
            let result = try run(
                executable: URL(fileURLWithPath: "/usr/bin/env"),
                arguments: ["git", "init", "-q", repository.path]
            )
            guard result.status == 0 else {
                throw V4L2ModuleProvenance.Failure("cannot initialize fixture repository")
            }
        }
    }
}

private struct CommandResult {
    let status: Int32
    let stdout: Data
    let stderr: Data
}

private func run(
    executable: URL,
    arguments: [String],
    workingDirectory: URL? = nil,
    environment: [String: String] = [:]
) throws -> CommandResult {
    let process = Process()
    process.executableURL = executable
    process.arguments = arguments
    process.currentDirectoryURL = workingDirectory
    process.environment = ProcessInfo.processInfo.environment.merging(environment) { _, new in new }
    let output = Pipe()
    let error = Pipe()
    process.standardOutput = output
    process.standardError = error
    try process.run()
    let stdout = output.fileHandleForReading.readDataToEndOfFile()
    let stderr = error.fileHandleForReading.readDataToEndOfFile()
    process.waitUntilExit()
    return CommandResult(status: process.terminationStatus, stdout: stdout, stderr: stderr)
}

extension V4L2ModuleProvenance.Pins {
    fileprivate func replacingHash(_ field: String, with value: String) -> Self {
        Self(
            upstreamRevision: upstreamRevision,
            builderRevision: builderRevision,
            sourceSHA256: field == "source" ? value : sourceSHA256,
            patchedSourceSHA256: patchedSourceSHA256,
            recipeSHA256: field == "recipe" ? value : recipeSHA256,
            freshPatchSHA256: field == "freshPatch" ? value : freshPatchSHA256,
            patchSHA256: field == "patch" ? value : patchSHA256
        )
    }
}

private func sha256Data(_ data: Data) -> String {
    SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
}
