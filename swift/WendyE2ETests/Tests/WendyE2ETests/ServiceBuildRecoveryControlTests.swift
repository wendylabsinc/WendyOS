import Foundation
import Testing

@Suite
struct ServiceBuildRecoveryControlTests {
    @Test func builtDependentCanRemainUndeployed() throws {
        let app = "my-app"
        let partial = "localhost:5000/my-app-api:latest\nlocalhost:5000/my-app-worker:latest"
        func check(_ containers: String, _ images: String) throws {
            try ServiceBuildRecovery.requireInventory(
                app: app,
                partial: true,
                containers: containers,
                images: images
            )
        }
        try check("unrelated\nmy-app_api\nmy-app-peer_backend", partial)
        for extra in ["my-app_worker", "my-app_backend", "my-app", "my-app_unexpected"] {
            #expect(throws: AppTerminalError.self) { try check("my-app_api\n" + extra, partial) }
        }
        #expect(throws: AppTerminalError.self) {
            try check("my-app_api", "localhost:5000/my-app-api:latest")
        }
        #expect(throws: AppTerminalError.self) {
            try check("my-app_api", partial + "\nlocalhost:5000/my-app-backend:latest")
        }
        #expect(throws: AppTerminalError.self) {
            try ServiceBuildRecovery.requireInventory(
                app: app,
                partial: false,
                containers: "my-app_api",
                images: partial
            )
        }
    }

    @Test func independentContextsAndExactPackagedBytes() throws {
        let project = FileManager.default.temporaryDirectory.appendingPathComponent(
            UUID().uuidString
        )
        try FileManager.default.createDirectory(at: project, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: project) }
        try ServiceBuildRecovery.prepare(at: project, port: 8000)
        let manifest = try #require(
            JSONSerialization.jsonObject(
                with: Data(contentsOf: project.appendingPathComponent("wendy.json"))
            ) as? [String: Any]
        )
        let services = try #require(manifest["services"] as? [String: [String: Any]])
        #expect(Set(services.keys) == ["api", "backend", "worker"])
        for (index, role) in ["api", "backend", "worker"].enumerated() {
            let service = try #require(services[role])
            #expect(service["dependsOn"] as? [String] == (role == "worker" ? ["backend"] : nil))
            #expect(service["context"] as? String == role)
            #expect(service["env"] as? [String: String] == ["E2E_HTTP_PORT": String(8000 + index)])
            let context = project.appendingPathComponent(role)
            let input = context.appendingPathComponent(role + "-release.txt")
            let exists = FileManager.default.fileExists(atPath: input.path)
            #expect(exists == (role != "backend"))
            let recipe = try String(
                contentsOf: context.appendingPathComponent("Dockerfile"),
                encoding: .utf8
            )
            #expect(recipe.hasPrefix("FROM " + HTTPAppFixture.prebuiltImage + "\n"))
            #expect(recipe.contains("\nCOPY " + role + "-release.txt release\n"))
            if exists {
                let release = context.appendingPathComponent("release")
                try FileManager.default.copyItem(at: input, to: release)
                func verify() throws {
                    try ServiceBuildRecovery.requirePayload(
                        app: project.lastPathComponent,
                        role: role,
                        root: context
                    )
                }
                try verify()
                try Data("wrong release".utf8).write(to: release)
                #expect(throws: AppTerminalError.self) { try verify() }
                try Data(contentsOf: input).write(to: release)
                try Data("stale main".utf8).write(to: context.appendingPathComponent("main.py"))
                #expect(throws: AppTerminalError.self) { try verify() }
            }
        }
    }
}
