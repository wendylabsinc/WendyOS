#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    #if os(macOS)
        import Darwin
    #else
        import Glibc
    #endif

    @Suite struct SourceBuildInputTests {
        private func scratch() throws -> URL {
            let canonical = try #require(realpath(FileManager.default.temporaryDirectory.path, nil))
            defer { free(canonical) }
            let path = URL(fileURLWithPath: String(cString: canonical)).appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: path,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            return path
        }

        @Test func copiesOriginalTutorialBytesModesAndOnlyChangesTheAppIdentity() throws {
            let fm = FileManager.default
            let root = try scratch()
            defer { try? fm.removeItem(at: root) }
            let example = CLIAndAgentScenario.repositoryRootDirectoryURL().appendingPathComponent(
                "Examples/StagefileGettingStarted"
            )
            let project = root.appendingPathComponent("owned")
            try fm.createDirectory(at: project, withIntermediateDirectories: false)
            try SourceBuildFixture.copyTutorial(from: example, to: project)
            let inputs = [
                "app.py", "requirements.txt", "build.stagefile.yaml", "build.stagefile.lock.yaml",
            ]
            #expect(
                Set(try fm.contentsOfDirectory(atPath: project.path))
                    == Set(inputs + ["wendy.json"])
            )
            for name in inputs {
                let src = example.appendingPathComponent(name)
                let dst = project.appendingPathComponent(name)
                #expect(try Data(contentsOf: src) == Data(contentsOf: dst))
                let original =
                    try fm.attributesOfItem(atPath: src.path)[.posixPermissions] as? NSNumber
                let actual =
                    try fm.attributesOfItem(atPath: dst.path)[.posixPermissions] as? NSNumber
                #expect(original != nil && actual == original)
            }
            func manifest(_ dir: URL) throws -> [String: Any] {
                try #require(
                    JSONSerialization.jsonObject(
                        with: Data(contentsOf: dir.appendingPathComponent("wendy.json"))
                    ) as? [String: Any]
                )
            }
            var expected = try manifest(example)
            expected["appId"] = project.lastPathComponent
            #expect(
                try JSONSerialization.data(withJSONObject: expected, options: .sortedKeys)
                    == JSONSerialization.data(
                        withJSONObject: manifest(project),
                        options: .sortedKeys
                    )
            )
            let other = root.appendingPathComponent("other")
            try fm.createDirectory(at: other, withIntermediateDirectories: false)
            #expect(throws: AppTerminalError.self) {
                try SourceBuildFixture.copyTutorial(from: project, to: other)
            }
            #expect(try fm.contentsOfDirectory(atPath: other.path).isEmpty)
        }

        @Test func readsOnlyTheReferencedBuildLogBeforeCleanup() async throws {
            let fm = FileManager.default
            let root = try scratch()
            defer { try? fm.removeItem(at: root) }
            let tmp = root.appendingPathComponent("session")
            try fm.createDirectory(at: tmp, withIntermediateDirectories: false)
            let file = tmp.appendingPathComponent("wendy-build-image-123.log")
            let content = String(repeating: "owned log output\n", count: 12000)
            try Data(content.utf8).write(to: file)
            let cli = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path,
                env: ["TMPDIR": tmp.path]
            )
            let observed = await SourceBuildFixture.recordBuildFailureLog(
                cli,
                stderr: "build failed\n  Build log: " + file.path + "\n"
            )
            let identical = observed?.utf8.elementsEqual(content.utf8) == true
            #expect(identical)
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            func refuse(_ session: WendyE2ESession, _ candidate: URL) async throws {
                let result = try await session.run(
                    executable: tool.path,
                    arguments: ["_build-failure-log", candidate.path],
                    timeoutSeconds: 3
                )
                #expect(result.status.isFailure && !result.timedOut && result.stdout.isEmpty)
            }
            let badName = tmp.appendingPathComponent("wendy-build-image-test.log")
            try Data(content.utf8).write(to: badName)
            try await refuse(cli, badName)
            let outside = root.appendingPathComponent(file.lastPathComponent)
            try Data(content.utf8).write(to: outside)
            try await refuse(cli, outside)
            let link = tmp.appendingPathComponent("wendy-build-image-1.log")
            try fm.createSymbolicLink(at: link, withDestinationURL: outside)
            try await refuse(cli, link)
            try fm.removeItem(at: link)
            try fm.linkItem(at: outside, to: link)
            try await refuse(cli, link)
            try fm.removeItem(at: link)
            try fm.createDirectory(at: link, withIntermediateDirectories: false)
            try await refuse(cli, link)
            try fm.removeItem(at: link)
            try #require(mkfifo(link.path, 0o600) == 0)
            try await refuse(cli, link)
            if geteuid() == 0 {
                let differentOwner = tmp.appendingPathComponent("wendy-build-image-45.log")
                try Data(content.utf8).write(to: differentOwner)
                try #require(chown(differentOwner.path, 65534, gid_t.max) == 0)
                try await refuse(cli, differentOwner)
            }
            let alias = root.appendingPathComponent("alias")
            try fm.createSymbolicLink(at: alias, withDestinationURL: tmp)
            let indirect = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path,
                env: ["TMPDIR": alias.path]
            )
            try await refuse(indirect, alias.appendingPathComponent(file.lastPathComponent))
        }
    }
#endif
