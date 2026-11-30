import Foundation
import Testing
import WendyE2ETesting

struct ServiceHookReceipt: Decodable {
    struct Hook: Decodable {
        let service: String
        let pid: Int
    }
    let fast, slow: HTTPAppFixture.Response
    let hooks: [String: Hook]
    let fastHookPID: Int
}

actor HTTPBuildResources {
    private var cleanup: String?

    func claim(_ cli: WendyE2ESession, app: HTTPAppFixture, slow: Int? = nil) async throws {
        let script = HTTPAppFixture.supportDirectory.appendingPathComponent("hook_resources.py").path
        let check = "python3 -I \(HTTPAppFixture.quote(script))"
        let shape = slow == nil ? "--single " : ""
        let args = shape + "\(app.app) \(app.port)" + (slow.map { " " + String($0) } ?? "")
        try await cli.sh("\(check) preflight \(args)")
        cleanup = "\(check) cleanup \(args)"
    }

    func clean(_ cli: WendyE2ESession) async throws {
        guard let cleanup else { return }
        do { try await cli.sh(cleanup) }
        catch {
            Issue.record("Managed build resource cleanup failed: \(error)")
            throw error
        }
    }
}
