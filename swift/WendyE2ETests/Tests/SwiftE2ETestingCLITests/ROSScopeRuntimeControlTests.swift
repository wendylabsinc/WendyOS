#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @testable import SwiftE2ETestingCLI

    @Suite
    struct ROSScopeRuntimeControlTests {
        private let repository = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()

        private func runtimeScript() throws -> String {
            try String(
                contentsOf: repository.appendingPathComponent(
                    ".github/scripts/test-ros-scope-runtime.sh"
                ),
                encoding: .utf8
            )
        }

        private func cleanupFunction() throws -> String {
            let source = try runtimeScript()
            let startMarker = "  cleanup() {\n"
            let endMarker = "\n  }\n  trap cleanup EXIT"
            let start = try #require(source.range(of: startMarker))
            let end = try #require(
                source.range(of: endMarker, range: start.upperBound..<source.endIndex)
            )
            return "cleanup() {\n" + source[start.upperBound..<end.lowerBound] + "\n}\n"
        }

        private func verificationProgram() throws -> String {
            let source = try runtimeScript()
            let start = try #require(source.range(of: "<<'VERIFY'\n"))
            let end = try #require(
                source.range(of: "\nVERIFY", range: start.upperBound..<source.endIndex)
            )
            return String(source[start.upperBound..<end.lowerBound])
        }

        private func exerciseCleanup(interrupted: Int, drained: Int) async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let files = FileManager.default
            let work = root.appendingPathComponent("owned-work")
            let neighbor = root.appendingPathComponent("unrelated")
            try files.createDirectory(at: work, withIntermediateDirectories: false)
            try Data("fixture data".utf8).write(to: work.appendingPathComponent("keep"))
            try Data("untouched".utf8).write(to: neighbor)

            let command = """
                set -euo pipefail
                prepared="$1"; work="$1/owned-work"; case_name=normal
                namespace_started=1; namespace_drained=\(drained); interrupted=\(interrupted)
                \(try cleanupFunction())
                cleanup
                """
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let path = ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin"
            let result = try await session.run(
                executable: "/bin/bash",
                arguments: ["-c", command, "cleanup-check", root.path],
                environment: ["HOME": root.path, "PATH": path, "TMPDIR": root.path],
                timeoutSeconds: 5
            )

            let retained = interrupted != 0 || drained == 0
            #expect(result.status.exitCode == (retained ? 1 : 0))
            #expect(!result.timedOut)
            #expect(files.fileExists(atPath: work.path) == retained)
            #expect(try String(contentsOf: neighbor, encoding: .utf8) == "untouched")
            if retained {
                #expect(
                    try Data(contentsOf: work.appendingPathComponent("keep"))
                        == Data("fixture data".utf8)
                )
                #expect(
                    result.stderr.contains(
                        "Retaining owned work because namespace drain is uncertain"
                    )
                )
            }

            let receipt = try CoverageIO.read(root.appendingPathComponent("normal-cleanup.json"))
            #expect(receipt["status"] as? String == (retained ? "retained-uncertain" : "removed"))
            #expect(receipt["work"] as? String == work.path)
        }

        @Test
        func `uncertain namespace drain retains only the owned work`() async throws {
            try await exerciseCleanup(interrupted: 0, drained: 0)
        }

        @Test
        func `direct interruption retains only the owned work`() async throws {
            try await exerciseCleanup(interrupted: 1, drained: 1)
        }

        #if os(Linux)
            @Test
            func `a reaped namespace removes the owned work`() async throws {
                try await exerciseCleanup(interrupted: 0, drained: 1)
            }
        #endif

        @Test
        func `admits the exact prepared inputs from an unrelated working directory`()
            async throws
        {
            try await exercisePreparedInputs(changed: nil)
        }

        @Test(arguments: ["staged", "source", "archive"])
        func `rejects each changed prepared input before namespace start`(
            changed: String
        )
            async throws
        {
            try await exercisePreparedInputs(changed: changed)
        }

        private func exercisePreparedInputs(changed: String?) async throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let files = FileManager.default
            let prepared = root.appendingPathComponent("prepared")
            let source = root.appendingPathComponent("source")
            let context = prepared.appendingPathComponent("context")
            try files.createDirectory(at: context, withIntermediateDirectories: true)
            try files.createDirectory(at: source, withIntermediateDirectories: false)

            let staged = context.appendingPathComponent("production-observe.py")
            let tracked = source.appendingPathComponent("observe.py")
            let archive = prepared.appendingPathComponent("ros-image.tar")
            try Data("exact staged source".utf8).write(to: staged)
            try Data("exact tracked source".utf8).write(to: tracked)
            try Data("inert image identity test; not an OCI image".utf8).write(to: archive)

            let stagedDigest = try CoverageIO.sha256(Data(contentsOf: staged))
            let sourceDigest = try CoverageIO.sha256(Data(contentsOf: tracked))
            let archiveDigest = try CoverageIO.sha256(Data(contentsOf: archive))
            let manifest: [String: Any] = [
                "status": "prepared",
                "cleanup_errors": [String](),
                "staged_sha256": [staged.lastPathComponent: stagedDigest],
                "source_sha256": [tracked.lastPathComponent: sourceDigest],
                "archive_sha256": archiveDigest,
            ]
            try JSONSerialization.data(withJSONObject: manifest, options: [.prettyPrinted])
                .write(to: prepared.appendingPathComponent("manifest.json"))

            let target: URL
            let expectedDiagnostic: String?
            switch changed {
            case "staged":
                target = staged
                expectedDiagnostic = "staged runtime source changed"
            case "source":
                target = tracked
                expectedDiagnostic = "prepared fixture differs from current source"
            case "archive":
                target = archive
                expectedDiagnostic = "ROS image archive changed"
            default:
                target = URL(fileURLWithPath: "/dev/null")
                expectedDiagnostic = nil
            }
            if changed != nil { try Data("changed".utf8).write(to: target) }

            let verifier = prepared.appendingPathComponent("verify.py")
            try Data(verificationProgram().utf8).write(to: verifier)
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let path = ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin"
            let result = try await session.run(
                executable: "/usr/bin/env",
                arguments: ["python3", "-I", verifier.path, prepared.path, source.path],
                environment: ["HOME": root.path, "PATH": path, "TMPDIR": root.path],
                timeoutSeconds: 5,
                recording: .privateCommand
            )
            #expect(result.status.exitCode == (changed == nil ? 0 : 1))
            #expect(!result.timedOut)
            if let expectedDiagnostic {
                #expect(result.stderr.contains(expectedDiagnostic))
            } else {
                #expect(result.stderr.isEmpty)
            }
        }
    }
#endif
