#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @testable import SwiftE2ETestingCLI

    @Suite
    struct ROSScopeRuntimeControlTests {
        @Test
        func `accepts a normal runtime result only when both cases pass without skips`() throws {
            try ROSScopeRuntimeCase.normal.validate(
                testExitCode: 0,
                output: """
                    --- PASS: TestROS2ScopeRuntimeVisibility (1.00s)
                    ROS_OBSERVER_HOST_RUNTIME_VERIFIED
                    --- PASS: TestROSObserverHostRuntime (1.00s)
                    """
            )
            #expect(throws: (any Error).self) {
                try ROSScopeRuntimeCase.normal.validate(
                    testExitCode: 0,
                    output: "--- PASS: TestROS2ScopeRuntimeVisibility (1.00s)\n--- SKIP: unrelated"
                )
            }
            #expect(throws: (any Error).self) {
                try ROSScopeRuntimeCase.normal.validate(
                    testExitCode: 1,
                    output: "--- PASS: TestROS2ScopeRuntimeVisibility (1.00s)"
                )
            }
        }

        @Test
        func `accepts each negative control only at its expected assertion`() throws {
            try ROSScopeRuntimeCase.oldLoopback.validate(
                testExitCode: 1,
                output:
                    "--- FAIL: TestROS2ScopeRuntimeVisibility (1.00s)\nscope-network missing fresh device payloads"
            )
            try ROSScopeRuntimeCase.failOpenRoutes.validate(
                testExitCode: 1,
                output:
                    "--- FAIL: TestROS2ScopeRuntimeVisibility (1.00s)\nscope-unreadable-v6 leaked excluded"
            )
        }

        @Test(arguments: [ROSScopeRuntimeCase.oldLoopback, .failOpenRoutes])
        func `rejects negative controls that pass time out or fail elsewhere`(
            runtimeCase: ROSScopeRuntimeCase
        ) throws {
            let marker = try #require(runtimeCase.requiredFailure)
            for exitCode in [0, 124, 137] {
                #expect(throws: (any Error).self) {
                    try runtimeCase.validate(
                        testExitCode: exitCode,
                        output: "--- FAIL: TestROS2ScopeRuntimeVisibility (1.00s)\n\(marker)"
                    )
                }
            }
            #expect(throws: (any Error).self) {
                try runtimeCase.validate(
                    testExitCode: 1,
                    output: "--- FAIL: TestROS2ScopeRuntimeVisibility (1.00s)\nwrong failure"
                )
            }
        }

        @Test
        func `removes only owned work after a drained namespace`() throws {
            try exerciseCleanup(
                interrupted: false,
                namespaceStarted: true,
                namespaceDrained: true,
                mountedWork: false,
                retained: false
            )
        }

        @Test
        func `retains owned work after direct interruption`() throws {
            try exerciseCleanup(
                interrupted: true,
                namespaceStarted: true,
                namespaceDrained: true,
                mountedWork: false,
                retained: true
            )
        }

        @Test
        func `retains owned work after uncertain namespace drain`() throws {
            try exerciseCleanup(
                interrupted: false,
                namespaceStarted: true,
                namespaceDrained: false,
                mountedWork: false,
                retained: true
            )
        }

        @Test
        func `retains owned work when a mount remains`() throws {
            try exerciseCleanup(
                interrupted: false,
                namespaceStarted: true,
                namespaceDrained: true,
                mountedWork: true,
                retained: true
            )
        }

        @Test
        func `accepts the exact prepared archive source and staged identities`() throws {
            let fixture = try preparedFixture()
            defer { try? FileManager.default.removeItem(at: fixture.root) }
            let validated = try ROSScopePreparedRuntime.verify(
                prepared: fixture.prepared,
                repository: fixture.repository
            )
            #expect(validated.manifest.status == "prepared")
            #expect(validated.manifest.image == "example.invalid/ros:test")
        }

        @Test(arguments: ["staged", "source", "archive"])
        func `rejects changed prepared source bytes before runtime setup`(changed: String) throws {
            let fixture = try preparedFixture()
            defer { try? FileManager.default.removeItem(at: fixture.root) }
            let target: URL
            switch changed {
            case "staged":
                target = fixture.prepared.appendingPathComponent("context/production-observe.py")
            case "source":
                target = fixture.repository.appendingPathComponent(
                    "go/simulator/go2/integration/lifecycle/observer/observe.py"
                )
            default:
                target = fixture.prepared.appendingPathComponent("ros-image.tar")
            }
            try Data("changed bytes".utf8).write(to: target)
            #expect(throws: (any Error).self) {
                try ROSScopePreparedRuntime.verify(
                    prepared: fixture.prepared,
                    repository: fixture.repository
                )
            }
        }

        @Test
        func `rejects an incomplete manifest before runtime setup`() throws {
            let fixture = try preparedFixture()
            defer { try? FileManager.default.removeItem(at: fixture.root) }
            let manifestURL = fixture.prepared.appendingPathComponent("manifest.json")
            var manifest = try #require(
                JSONSerialization.jsonObject(with: Data(contentsOf: manifestURL))
                    as? [String: Any]
            )
            manifest["cleanup_errors"] = ["image cleanup failed"]
            try JSONSerialization.data(withJSONObject: manifest, options: [.sortedKeys])
                .write(to: manifestURL)
            #expect(throws: (any Error).self) {
                try ROSScopePreparedRuntime.verify(
                    prepared: fixture.prepared,
                    repository: fixture.repository
                )
            }
        }

        private func preparedFixture() throws -> (
            root: URL,
            prepared: URL,
            repository: URL
        ) {
            let root = try CoverageIO.temporaryDirectory()
            let prepared = root.appendingPathComponent("prepared", isDirectory: true)
            let repository = root.appendingPathComponent("repository", isDirectory: true)
            let context = prepared.appendingPathComponent("context", isDirectory: true)
            try FileManager.default.createDirectory(at: context, withIntermediateDirectories: true)
            try FileManager.default.createDirectory(
                at: repository,
                withIntermediateDirectories: true
            )

            var stagedDigests: [String: String] = [:]
            for name in ROSScopeRuntimePreparation.stagedSources.keys.sorted() {
                let file = context.appendingPathComponent(name)
                let bytes = Data("staged \(name)".utf8)
                try bytes.write(to: file)
                stagedDigests[name] = try CoverageIO.sha256(bytes)
            }

            var sourceDigests: [String: String] = [:]
            for name in ROSScopeRuntimePreparation.sourceNames {
                let file = repository.appendingPathComponent(name)
                try FileManager.default.createDirectory(
                    at: file.deletingLastPathComponent(),
                    withIntermediateDirectories: true
                )
                let bytes = Data("source \(name)".utf8)
                try bytes.write(to: file)
                sourceDigests[name] = try CoverageIO.sha256(bytes)
            }

            let archive = Data("inert archive verifier input".utf8)
            try archive.write(to: prepared.appendingPathComponent("ros-image.tar"))
            let manifest: [String: Any] = [
                "status": "prepared",
                "base": ROSScopeRuntimePreparation.base,
                "image": "example.invalid/ros:test",
                "cleanup_errors": [String](),
                "architecture": "arm64",
                "staged_sha256": stagedDigests,
                "source_sha256": sourceDigests,
                "archive_sha256": try CoverageIO.sha256(archive),
            ]
            try JSONSerialization.data(withJSONObject: manifest, options: [.sortedKeys])
                .write(to: prepared.appendingPathComponent("manifest.json"))
            return (root, prepared, repository)
        }

        private func exerciseCleanup(
            interrupted: Bool,
            namespaceStarted: Bool,
            namespaceDrained: Bool,
            mountedWork: Bool,
            retained: Bool
        ) throws {
            let root = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: root) }
            let work = root.appendingPathComponent("owned-work", isDirectory: true)
            let neighbor = root.appendingPathComponent("unrelated")
            try FileManager.default.createDirectory(at: work, withIntermediateDirectories: false)
            try Data("fixture data".utf8).write(to: work.appendingPathComponent("keep"))
            try Data("untouched".utf8).write(to: neighbor)

            let result = try ROSScopeRuntimeCleanup.finish(
                work: work,
                interrupted: interrupted,
                namespaceStarted: namespaceStarted,
                namespaceDrained: namespaceDrained,
                mountedWork: mountedWork
            )
            #expect(result == retained)
            #expect(FileManager.default.fileExists(atPath: work.path) == retained)
            #expect(try String(contentsOf: neighbor, encoding: .utf8) == "untouched")
            if retained {
                #expect(
                    try Data(contentsOf: work.appendingPathComponent("keep"))
                        == Data("fixture data".utf8)
                )
            }
        }
    }
#endif
