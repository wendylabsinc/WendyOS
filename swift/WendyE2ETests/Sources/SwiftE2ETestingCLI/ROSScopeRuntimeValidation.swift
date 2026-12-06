#if os(macOS) || os(Linux)
    import ArgumentParser
    import Foundation
    import WendyE2ETesting

    enum ROSScopeRuntimeCase: String, CaseIterable, Sendable {
        case normal
        case oldLoopback = "old-loopback"
        case failOpenRoutes = "fail-open-routes"

        var binaryName: String? {
            switch self {
            case .normal: nil
            case .oldLoopback: "old-loopback.test"
            case .failOpenRoutes: "fail-open-routes.test"
            }
        }

        var testSelection: String {
            switch self {
            case .normal:
                "^(TestROS2ScopeRuntimeVisibility|TestROSObserverHostRuntime)$"
            case .oldLoopback, .failOpenRoutes:
                "^TestROS2ScopeRuntimeVisibility$"
            }
        }

        var requiredFailure: String? {
            switch self {
            case .normal: nil
            case .oldLoopback: "scope-network missing fresh device payloads"
            case .failOpenRoutes: "scope-unreadable-v6 leaked excluded"
            }
        }

        func validate(testExitCode: Int, output: String) throws {
            switch self {
            case .normal:
                guard testExitCode == 0,
                    output.contains("--- PASS: TestROSObserverHostRuntime "),
                    output.contains("ROS_OBSERVER_HOST_RUNTIME_VERIFIED"),
                    output.contains("--- PASS: TestROS2ScopeRuntimeVisibility "),
                    !output.contains("--- SKIP:")
                else { throw ValidationError("normal ROS runtime case did not pass exactly") }
            case .oldLoopback, .failOpenRoutes:
                guard testExitCode != 0, testExitCode != 124, testExitCode != 137,
                    output.contains("--- FAIL: TestROS2ScopeRuntimeVisibility "),
                    let marker = requiredFailure, output.contains(marker)
                else {
                    throw ValidationError("\(rawValue) did not reach its expected DDS assertion")
                }
            }
        }
    }

    enum ROSScopeRuntimeCleanup {
        static func retainsWork(
            interrupted: Bool,
            namespaceStarted: Bool,
            namespaceDrained: Bool,
            mountedWork: Bool
        ) -> Bool {
            interrupted || (namespaceStarted && !namespaceDrained) || mountedWork
        }

        static func finish(
            work: URL,
            interrupted: Bool,
            namespaceStarted: Bool,
            namespaceDrained: Bool,
            mountedWork: Bool
        ) throws -> Bool {
            let retained = retainsWork(
                interrupted: interrupted,
                namespaceStarted: namespaceStarted,
                namespaceDrained: namespaceDrained,
                mountedWork: mountedWork
            )
            if !retained { try FileManager.default.removeItem(at: work) }
            return retained
        }
    }

    struct ROSScopePreparedRuntime {
        let manifest: ROSScopeRuntimePreparation.Manifest
        let prepared: URL

        static func verify(prepared: URL, repository: URL) throws -> Self {
            let manifestURL = prepared.appendingPathComponent("manifest.json")
            let raw = try CoverageIO.read(manifestURL)
            guard raw["status"] as? String == "prepared",
                (raw["cleanup_errors"] as? [String])?.isEmpty == true,
                let staged = raw["staged_sha256"] as? [String: String], !staged.isEmpty,
                let sources = raw["source_sha256"] as? [String: String],
                let archive = raw["archive_sha256"] as? String, archive.count == 64,
                let image = raw["image"] as? String, !image.isEmpty
            else { throw ValidationError("prepared ROS runtime manifest is incomplete") }

            guard Set(sources.keys) == Set(ROSScopeRuntimePreparation.sourceNames) else {
                throw ValidationError("prepared ROS source identities changed")
            }
            guard Set(staged.keys) == Set(ROSScopeRuntimePreparation.stagedSources.keys) else {
                throw ValidationError("prepared ROS staged identities changed")
            }

            let context = prepared.appendingPathComponent("context", isDirectory: true)
            for name in staged.keys.sorted() {
                guard URL(fileURLWithPath: name).lastPathComponent == name else {
                    throw ValidationError("unsafe staged runtime source name")
                }
                let file = context.appendingPathComponent(name)
                guard try ROSScopeRuntimePreparation.sha256(file) == staged[name] else {
                    throw ValidationError("staged runtime source changed: \(name)")
                }
            }
            for name in sources.keys.sorted() {
                let file = repository.appendingPathComponent(name)
                guard try ROSScopeRuntimePreparation.sha256(file) == sources[name] else {
                    throw ValidationError("prepared fixture differs from current source: \(name)")
                }
            }
            let archiveFile = prepared.appendingPathComponent("ros-image.tar")
            guard try ROSScopeRuntimePreparation.sha256(archiveFile) == archive else {
                throw ValidationError("ROS image archive changed")
            }

            return Self(
                manifest: try JSONDecoder().decode(
                    ROSScopeRuntimePreparation.Manifest.self,
                    from: Data(contentsOf: manifestURL)
                ),
                prepared: prepared
            )
        }
    }
#endif
