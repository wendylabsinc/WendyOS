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
    private var composeDirectory: (url: URL, identity: [UInt64])?

    func createComposeDirectory(_ cli: WendyE2ESession, app: String) throws -> URL {
        let work = try #require(cli.workingDirectory)
        let url = URL(fileURLWithPath: work).appendingPathComponent(
            "compose-build-arguments-" + app
        )
        try FileManager.default.createDirectory(
            at: url,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        composeDirectory = (url, try directoryIdentity(url))
        let project = url.appendingPathComponent(app)
        try FileManager.default.createDirectory(at: project, withIntermediateDirectories: false)
        return project
    }

    private func directoryIdentity(_ url: URL) throws -> [UInt64] {
        let attributes = try FileManager.default.attributesOfItem(atPath: url.path)
        guard url.resolvingSymlinksInPath().path == url.path,
            attributes[.type] as? FileAttributeType == .typeDirectory,
            let filesystem = attributes[.systemNumber] as? NSNumber,
            let inode = attributes[.systemFileNumber] as? NSNumber
        else { throw AppTerminalError("Expected the original Compose project directory") }
        return [filesystem.uint64Value, inode.uint64Value]
    }

    enum Project {
        case single
        case serviceHooks(Int)
        case composeArguments(Int)
    }

    func claim(_ cli: WendyE2ESession, app: HTTPAppFixture, project: Project = .single) async throws
    {
        let script = HTTPAppFixture.supportDirectory.appendingPathComponent("hook_resources.py")
            .path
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
        defer {
            if let project = composeDirectory {
                do {
                    guard try directoryIdentity(project.url) == project.identity else {
                        throw AppTerminalError("Compose project replaced")
                    }
                    try FileManager.default.removeItem(at: project.url)
                    composeDirectory = nil
                } catch { Issue.record("Compose project cleanup failed: \(error)") }
            }
        }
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
