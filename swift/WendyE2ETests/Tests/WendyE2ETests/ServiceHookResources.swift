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

actor ServicePairResources {
    private var cleanup: String?

    enum Project { case serviceHooks, composeArguments }

    func claim(
        _ cli: WendyE2ESession, app: HTTPAppFixture, secondPort: Int, project: Project
    ) async throws {
        let script = HTTPAppFixture.supportDirectory.appendingPathComponent("hook_resources.py").path
        let check = "python3 -I \(HTTPAppFixture.quote(script))"
        let roles = project == .composeArguments ? "--compose-arguments " : ""
        let args = "\(app.app) \(roles)\(app.port) \(secondPort)"
        try await cli.sh("\(check) preflight \(args)")
        cleanup = "\(check) cleanup \(args)"
    }

    func clean(_ cli: WendyE2ESession) async throws {
        guard let cleanup else { return }
        do {
            try await cli.sh(cleanup)
            self.cleanup = nil
        } catch {
            Issue.record("Service resource cleanup failed: \(error)")
            throw error
        }
    }
}
