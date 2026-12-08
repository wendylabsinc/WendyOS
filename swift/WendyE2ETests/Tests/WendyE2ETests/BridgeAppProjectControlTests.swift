import Foundation
import Testing

@Suite
struct BridgeAppProjectControlTests {
    private let app = "bridge-control"
    private let image = "registry.example/bridge@sha256:" + String(repeating: "a", count: 64)
    private let service = "print('bridge service')\n"

    private func object(_ text: String) throws -> [String: Any] {
        try #require(JSONSerialization.jsonObject(with: Data(text.utf8)) as? [String: Any])
    }

    private func check(mode: BridgeAppFixture.Mode, entitlements: [[String: String]]) throws {
        let documents = try BridgeAppProject.documents(
            app: app,
            image: image,
            mode: mode,
            service: service
        )
        let project = try object(documents.project)
        #expect(project["appId"] as? String == app)
        #expect(project["platform"] as? String == "linux")
        #expect(project["isolation"] as? String == "isolated")
        #expect(project["entitlements"] as? [[String: String]] == entitlements)

        let compose = try object(documents.compose)
        let services = try #require(compose["services"] as? [String: [String: Any]])
        let web = try #require(services["web"])
        #expect(web["image"] as? String == image)
        let command = try #require(web["command"] as? [String])
        try #require(command.count == 5)
        #expect(Array(command.prefix(3)) == ["python3", "-I", "-c"])
        #expect(command[3].contains("Path(path).write_text(sys.argv[1])"))
        #expect(command[3].contains("os.execv(sys.executable"))
        #expect(command[4] == service)
    }

    @Test
    func `writes the bridge egress project with its deployed service`() throws {
        try check(mode: .egress, entitlements: [["type": "network", "mode": "bridge"]])
    }

    @Test
    func `adds the Avahi entitlement without changing the service command`() throws {
        try check(
            mode: .avahi,
            entitlements: [["type": "network", "mode": "bridge"], ["type": "avahi"]]
        )
    }
}
