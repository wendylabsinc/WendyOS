import Foundation
import Testing
import WendyE2ETesting

extension `'wendy run'` {
    /**
     An attached services-map deployment starts fast even while its dependency
     slow is running with its readiness port closed. The fast and app-level CLI
     hooks run exactly once before release. An exec into slow opens its gate,
     then its own hook receives that service's HTTP identity. Ctrl-C reaps the
     attached run and its still-running fast hook.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled && ProcessInfo.processInfo.environment["WENDY_E2E_SOURCE_BUILD"] == "true"))
    func `isolates attached service readiness and app-level postStart hooks`() async throws {
        let resources = ServiceHookResources()
        try await HTTPAppFixture.runDirect(managedAfter: { cli, _ in try await resources.clean(cli) }) { cli, _ in
            try #require(!WendyE2EEnvironment.parallel && cli.machine.os == .linux)
            for key in [
                "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_CONFIG", "BUILDX_CONFIG",
                "BUILDKIT_HOST", "WENDY_BUILDKIT_HOST",
            ] {
                try #require((ProcessInfo.processInfo.environment[key] ?? "").isEmpty, "Unexpected \(key)")
            }
            try await HTTPAppFixture.withProject(cli: cli, imageMayBeImported: false) { app in
                let slow = try await HTTPAppFixture.allocateManagedPort(cli, excluding: app.port)
                try await resources.claim(cli, app: app, slow: slow)
                let driver = HTTPAppFixture.supportDirectory.appendingPathComponent("service_hooks.py").path
                let run = "\(app.command) run --prefix \(app.app) --builder docker --skip-cloud-registration --no-restart"
                let command = """
                    env WENDY_BUILDX_BUILDER=\(app.app) DOCKER_HOST=unix:///run/docker.sock \
                    XDG_CACHE_HOME="$HOME/cache-\(app.app)" python3 -I \(HTTPAppFixture.quote(driver)) \
                    run \(app.app) \(app.port) \(slow) \(HTTPAppFixture.prebuiltImage) \(run)
                    """
                let receipt = try await cli.sh(command) { result in
                    try result.requireSuccess()
                    return try JSONDecoder().decode(ServiceHookReceipt.self, from: Data(result.stdout.utf8))
                }
                #expect(receipt.fast.app == app.app && receipt.slow.app == app.app)
                #expect(receipt.fast.version == "fast" && receipt.slow.version == "slow")
                #expect(receipt.fast.instance != receipt.slow.instance)
                #expect(receipt.hooks["group"]?.service == "")
                for name in ["fast", "slow"] { #expect(receipt.hooks[name]?.service == name) }
                #expect(receipt.hooks["fast"]?.pid == receipt.fastHookPID)
            }
        }
    }
}

private struct ServiceHookReceipt: Decodable {
    struct Hook: Decodable {
        let service: String
        let pid: Int
    }
    let fast, slow: HTTPAppFixture.Response
    let hooks: [String: Hook]
    let fastHookPID: Int
}

private actor ServiceHookResources {
    private var cleanup: String?

    func claim(_ cli: WendyE2ESession, app: HTTPAppFixture, slow: Int) async throws {
        let script = HTTPAppFixture.supportDirectory.appendingPathComponent("hook_resources.py").path
        let check = "python3 -I \(HTTPAppFixture.quote(script))"
        let args = "\(app.app) \(app.port) \(slow)"
        try await cli.sh("\(check) preflight \(args)")
        cleanup = "\(check) cleanup \(args)"
    }

    func clean(_ cli: WendyE2ESession) async throws {
        guard let cleanup else { return }
        do { try await cli.sh(cleanup) }
        catch {
            Issue.record("Service hook resource cleanup failed: \(error)")
            throw error
        }
    }
}
