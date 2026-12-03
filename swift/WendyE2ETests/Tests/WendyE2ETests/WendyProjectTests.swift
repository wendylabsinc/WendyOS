import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy project'` {
    /**
     The terminal editor changes one selected service at a time. Discarding the
     menu or declining the save confirmation preserves the original manifest
     bytes. Reviewing and saving persistence for the API service changes only
     that service, retaining its dependency, the database service, source files,
     and full permissions. The manifest remains a regular owned file at its
     original path. Fresh inspection and validation see the saved data.
     */
    @Test(.enabled(if: ProjectAuthoringFixture.supported, ProjectAuthoringFixture.prerequisite))
    func `discards then reviews and saves a service capability interactively`() async throws {
        let directory = AuthoringDirectory()
        try await ProjectAuthoringFixture.scenario(kind: "services", directory: directory).run(
            authenticated: false
        ) {
            cli,
            _ in
            let state = try await directory.state()
            let before = try await ProjectAuthoringFixture.observe(cli, root: state.root)
            let original = try #require(before["manifest"] as? [String: Any])
            let namespace = state.appID + "-data"
            for ending in ["discard", "decline"] {
                let transcript = try await ProjectAuthoringFixture.terminal(
                    cli,
                    root: state.root,
                    name: ending,
                    configDirectory: AuthoringDirectory.config(in: state.root),
                    arguments: ["project"],
                    steps: ProjectAuthoringFixture.storageSteps(
                        namespace: namespace,
                        ending: ending
                    )
                )
                if ending == "decline" { #expect(transcript.contains("No changes saved.")) }
                let unchanged = try await ProjectAuthoringFixture.observe(cli, root: state.root)
                #expect(unchanged as NSDictionary == before as NSDictionary)
                try await ProjectAuthoringFixture.inspectInFreshProcesses(
                    cli,
                    root: state.root,
                    expected: original
                )
            }
            _ = try await ProjectAuthoringFixture.terminal(
                cli,
                root: state.root,
                name: "save",
                configDirectory: AuthoringDirectory.config(in: state.root),
                arguments: ["project"],
                steps: ProjectAuthoringFixture.storageSteps(namespace: namespace, ending: "save")
            )
            var expected = original
            var services = try #require(expected["services"] as? [String: Any])
            var api = try #require(services["api"] as? [String: Any])
            api["entitlements"] = [
                ["type": "persist", "name": namespace, "path": "/data/authoring"]
            ]
            services["api"] = api
            expected["services"] = services
            let saved = try await ProjectAuthoringFixture.observe(cli, root: state.root)
            #expect(saved["manifest"] as? NSDictionary == expected as NSDictionary)
            try #require(saved["mode"] as? Int == 0o640)
            var filesBefore = try #require(before["files"] as? [String: Any])
            var filesAfter = try #require(saved["files"] as? [String: Any])
            var manifestBefore = try #require(filesBefore["wendy.json"] as? [String: Any])
            var manifestAfter = try #require(filesAfter["wendy.json"] as? [String: Any])
            try #require(manifestBefore["type"] as? String == "file")
            try #require(manifestAfter["type"] as? String == "file")
            try #require(manifestAfter["links"] as? Int == 1)
            // Only the saved content may change; retain path type, owner,
            // link count, and all permission bits in the tree comparison.
            manifestBefore.removeValue(forKey: "contents")
            manifestAfter.removeValue(forKey: "contents")
            filesBefore["wendy.json"] = manifestBefore
            filesAfter["wendy.json"] = manifestAfter
            try #require(filesAfter as NSDictionary == filesBefore as NSDictionary)
            #expect(
                Set(filesAfter.keys) == [
                    "wendy.json", "api", "api/Dockerfile", "api/main.py", "db", "db/Dockerfile",
                    "db/main.py",
                ]
            )
            try await ProjectAuthoringFixture.inspectInFreshProcesses(
                cli,
                root: state.root,
                expected: expected
            )
        }
    }
}
