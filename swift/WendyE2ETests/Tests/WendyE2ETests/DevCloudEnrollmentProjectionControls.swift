#if os(macOS) || os(Linux)
    import Foundation
    import Testing

    struct DevCloudEnrollmentProjectionControls {
        private enum Failure: Error, Equatable, Sendable {
            case beforeLaunch, agentCleanup, runtimeInventory, runtimeCleanup
        }

        @Test(arguments: [
            "success", "already-removed", "launch-failure", "replaced-parent", "same-source",
            "redirected-leaf", "hardlinked-leaf", "agent-cleanup-failure",
            "runtime-cleanup-failure",
        ])
        func removesOnlyTheOwnedCopy(_ operation: String) async throws {
            let files = FileManager.default
            let home = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            let parent = home.appendingPathComponent(".wendy")
            let copy = parent.appendingPathComponent("config.json")
            let source = home.appendingPathComponent("owner.json")
            let privateState = home.appendingPathComponent("agent-state")
            let runtimeRoot = home.appendingPathComponent("runtime")
            let saved = home.appendingPathComponent("saved")
            let marker = Data("synthetic projection".utf8)
            try files.createDirectory(
                at: parent,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? files.removeItem(at: home) }
            try marker.write(to: source)
            try marker.write(to: copy)
            try files.createDirectory(at: privateState, withIntermediateDirectories: false)
            try files.createDirectory(at: runtimeRoot, withIntermediateDirectories: false)
            let privateMarker = privateState.appendingPathComponent("state")
            try Data("private Agent state".utf8).write(to: privateMarker)
            let runtimeMarker = runtimeRoot.appendingPathComponent("runtime state")
            try Data("private runtime state".utf8).write(to: runtimeMarker)
            try files.setAttributes([.posixPermissions: 0o600], ofItemAtPath: copy.path)
            var ran = false
            var failure: (any Error)?
            do {
                try await DevCloudEnrollmentProjection.withCleanup(
                    home: home.path,
                    work: home.path + "/work",
                    configDirectory: parent.path,
                    source: operation == "same-source" ? copy.path : source.path
                ) {
                    ran = true
                    switch operation {
                    case "already-removed": try files.removeItem(at: copy)
                    case "launch-failure": throw Failure.beforeLaunch
                    case "redirected-leaf", "hardlinked-leaf":
                        try files.removeItem(at: copy)
                        if operation == "redirected-leaf" {
                            try files.createSymbolicLink(at: copy, withDestinationURL: source)
                        } else {
                            try files.linkItem(at: source, to: copy)
                        }
                    case "replaced-parent":
                        try files.moveItem(at: parent, to: saved)
                        try files.createDirectory(
                            at: parent,
                            withIntermediateDirectories: false,
                            attributes: [.posixPermissions: 0o700]
                        )
                        try marker.write(to: copy)
                        throw Failure.beforeLaunch
                    case "agent-cleanup-failure": throw Failure.agentCleanup
                    case "runtime-cleanup-failure":
                        _ = try await DevCloudPrivateStore.inspectThenStop(
                            inspect: { throw Failure.runtimeInventory },
                            stop: { throw Failure.runtimeCleanup }
                        )
                    default: break
                    }
                }
            } catch { failure = error }
            #expect(try Data(contentsOf: source) == marker)
            #expect(ran == (operation != "same-source"))
            switch operation {
            case "replaced-parent":
                let pair = try #require(failure as? DevCloudEnrollmentProjection.CleanupFailure)
                #expect(pair.primary is Failure)
                #expect(pair.cleanup is AppTerminalError)
                #expect(try Data(contentsOf: saved.appendingPathComponent("config.json")) == marker)
                #expect(try Data(contentsOf: copy) == marker)
            case "same-source", "redirected-leaf", "hardlinked-leaf":
                #expect(failure is AppTerminalError)
                #expect(try Data(contentsOf: copy) == marker)
            case "agent-cleanup-failure":
                #expect(failure is Failure)
                #expect(!files.fileExists(atPath: copy.path))
                #expect(try Data(contentsOf: privateMarker) == Data("private Agent state".utf8))
            case "runtime-cleanup-failure":
                #expect(failure as? Failure == .runtimeCleanup)
                #expect(!files.fileExists(atPath: copy.path))
                #expect(try Data(contentsOf: privateMarker) == Data("private Agent state".utf8))
                #expect(try Data(contentsOf: runtimeMarker) == Data("private runtime state".utf8))
            default:
                if operation == "launch-failure" {
                    #expect(failure is Failure)
                } else {
                    #expect(failure == nil)
                }
                #expect(!files.fileExists(atPath: copy.path))
            }
        }
    }
#endif
