import Foundation
import Testing

@Suite
struct StagefileProjectControlTests {
    @Test func copiesDocumentedInputsAndModesThenAddsOneIndependentService() throws {
        let fm = FileManager.default
        let root = fm.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try fm.createDirectory(at: root, withIntermediateDirectories: false)
        defer { try? fm.removeItem(at: root) }
        let example = HTTPAppFixture.supportDirectory.deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Examples/IsolatedServices")
        let project = root.appendingPathComponent("owned")
        try fm.createDirectory(at: project, withIntermediateDirectories: false)
        try StagefileBuildFixture.copyServices(
            from: example,
            to: project,
            extraSource: "independent release"
        )
        let manifest = try #require(
            JSONSerialization.jsonObject(
                with: Data(contentsOf: project.appendingPathComponent("wendy.json"))
            ) as? [String: Any]
        )
        #expect(manifest["appId"] as? String == "owned")
        let services = try #require(manifest["services"] as? [String: [String: Any]])
        #expect(Set(services.keys) == ["api", "worker", "extra"])
        #expect(services["worker"]?["dependsOn"] as? [String] == ["api"])
        #expect(services["extra"] as? [String: String] == ["context": "./extra"])
        for role in ["api", "worker", "extra"] {
            for file in ["main.py", "build.stagefile.yaml", "build.stagefile.lock.yaml"] {
                let source = example.appendingPathComponent(
                    (role == "extra" ? "api" : role) + "/" + file
                )
                let dest = project.appendingPathComponent(role + "/" + file)
                let bytes =
                    role == "extra" && file == "main.py"
                    ? Data("independent release".utf8) : try Data(contentsOf: source)
                #expect(try Data(contentsOf: dest) == bytes)
                #expect(
                    try fm.attributesOfItem(atPath: dest.path)[.posixPermissions] as? Int
                        == fm.attributesOfItem(atPath: source.path)[.posixPermissions] as? Int
                )
            }
        }
        let invalid = root.appendingPathComponent("wrong-base")
        try fm.createDirectory(at: invalid, withIntermediateDirectories: false)
        try Data(#"{"services":{"worker":{},"api":{}}}"#.utf8).write(
            to: invalid.appendingPathComponent("wendy.json")
        )
        let untouched = root.appendingPathComponent("untouched")
        try fm.createDirectory(at: untouched, withIntermediateDirectories: false)
        #expect(throws: AppTerminalError.self) {
            try StagefileBuildFixture.copyServices(
                from: invalid,
                to: untouched,
                extraSource: "unused"
            )
        }
        #expect(try fm.contentsOfDirectory(atPath: untouched.path).isEmpty)
    }
}
