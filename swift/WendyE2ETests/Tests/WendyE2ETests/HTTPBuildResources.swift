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

    enum Project {
        case single
        case serviceHooks(Int)
        case composeArguments(Int)
    }

    func claim(_ cli: WendyE2ESession, app: HTTPAppFixture, project: Project = .single) async throws {
        let script = HTTPAppFixture.supportDirectory.appendingPathComponent("hook_resources.py").path
        let check = "python3 -I \(HTTPAppFixture.quote(script))"
        let args: String
        switch project {
        case .single:
            args = "--single \(app.app) \(app.port)"
        case .serviceHooks(let port):
            args = "\(app.app) \(app.port) \(port)"
        case .composeArguments(let port):
            args = "\(app.app) --compose-arguments \(app.port) \(port)"
        }
        try await cli.sh("\(check) preflight \(args)")
        cleanup = "\(check) cleanup \(args)"
    }

    func clean(_ cli: WendyE2ESession) async throws {
        guard let cleanup else { return }
        do {
            try await cli.sh(cleanup)
            self.cleanup = nil
        } catch {
            Issue.record("Managed build resource cleanup failed: \(error)")
            throw error
        }
    }
}
