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
    func `records the exact build inputs and binary digest`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let files = [
            "go/internal/agent/services/ipcam_output_queue_linux_test.go",
            "go/internal/agent/services/v4l2_output_compatibility_linux_test.go",
            ".github/scripts/test-v4l2-output-queue-module.sh",
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/OwnedCommand.swift",
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/V4L2ModuleProvenance.swift",
        ]
        for path in files {
            let file = fixture.builder.appending(path: path)
            try FileManager.default.createDirectory(
                at: file.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try Data("fixture \(path)\n".utf8).write(to: file)
        }
        let binary = fixture.root.appending(path: "services.test")
        try Data("compiled fixture binary".utf8).write(to: binary)
        let output = fixture.root.appending(path: "build.json")

        try V4L2ModuleProvenance.run(
            mode: .recordBuild,
            arguments: [output.path, fixture.builder.path, binary.path]
        )

        let report =
            try JSONSerialization.jsonObject(with: Data(contentsOf: output)) as? [String: Any]
        let digests = report?["files"] as? [String: String]
        #expect(report?["wendyos_revision"] as? String == fixture.pins.builderRevision)
        #expect(digests?.count == 6)
        #expect(digests?[binary.path] == sha256Data(try Data(contentsOf: binary)))
        #expect(
            digests?[files[0]]
                == sha256Data(try Data(contentsOf: fixture.builder.appending(path: files[0])))
        )
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.run(
                mode: .recordBuild,
                arguments: [output.path, fixture.builder.path, binary.path]
            )
        }
    }

    @Test
    func `applies reviewed patches in order and verifies the resulting source`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let expected = Data("synthetic source\nfirst patch\nsecond patch\n".utf8)
        let provenance = fixture.root.appending(path: "provenance.json")
        let report: [String: Any] = [
            "patches": fixture.patchPaths.map { fixture.builder.appending(path: $0).path },
            "patched_source_sha256": sha256Data(expected),
        ]
        try JSONSerialization.data(withJSONObject: report).write(to: provenance)

        try V4L2ModuleProvenance.run(
            mode: .applyPatches,
            arguments: [fixture.source.path, provenance.path]
        )
        try V4L2ModuleProvenance.run(
            mode: .verifyPatched,
            arguments: [fixture.source.appending(path: "v4l2loopback.c").path, provenance.path]
        )
        #expect(try Data(contentsOf: fixture.source.appending(path: "v4l2loopback.c")) == expected)

        let wrong = fixture.root.appending(path: "wrong.json")
        try JSONSerialization.data(withJSONObject: [
            "patched_source_sha256": String(repeating: "0", count: 64)
        ]).write(to: wrong)
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.run(
                mode: .verifyPatched,
                arguments: [fixture.source.appending(path: "v4l2loopback.c").path, wrong.path]
            )
        }
    }

    @Test
    func `module receipt requires the expected release and kernel ABI`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let module = fixture.root.appending(path: "v4l2loopback.ko")
        try Data("module bytes".utf8).write(to: module)

        let receipt = try V4L2ModuleProvenance.moduleReceipt(
            module: module,
            kernelRelease: "6.8.0-test",
            version: "0.15.4",
            vermagic: "6.8.0-test SMP mod_unload",
            sourceVersion: "source-version"
        )
        #expect(receipt["kernel_release"] == "6.8.0-test")
        #expect(receipt["version"] == "0.15.4")
        #expect(receipt["sha256"] == sha256Data(try Data(contentsOf: module)))
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.moduleReceipt(
                module: module,
                kernelRelease: "6.8.0-test",
                version: "0.15.3",
                vermagic: "6.8.0-test SMP mod_unload",
                sourceVersion: "source-version"
            )
        }
        #expect(throws: (any Error).self) {
            try V4L2ModuleProvenance.moduleReceipt(
                module: module,
                kernelRelease: "6.8.0-test",
                version: "0.15.4",
                vermagic: "6.7.0-other SMP mod_unload",
                sourceVersion: "source-version"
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
                try Self.patchText(index: patchPaths.firstIndex(of: path)!)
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

        private static func patchText(index: Int) -> String {
            if index == 0 {
                return [
                    "diff --git a/v4l2loopback.c b/v4l2loopback.c",
                    "--- a/v4l2loopback.c",
                    "+++ b/v4l2loopback.c",
                    "@@ -1 +1,2 @@",
                    " synthetic source",
                    "+first patch",
                    "",
                ].joined(separator: "\n")
            }
            return [
                "diff --git a/v4l2loopback.c b/v4l2loopback.c",
                "--- a/v4l2loopback.c",
                "+++ b/v4l2loopback.c",
                "@@ -1,2 +1,3 @@",
                " synthetic source",
                " first patch",
                "+second patch",
                "",
            ].joined(separator: "\n")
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
