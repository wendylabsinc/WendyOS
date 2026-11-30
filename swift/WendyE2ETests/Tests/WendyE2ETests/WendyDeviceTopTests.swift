import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device top'` {
    /**
     Piped plain snapshots show the owned Compose group and its two services.
     JSON reports their aggregate. Both reflect the guest's kernel counters and
     the real task inventory before stop, while stopped, and after both HTTP
     services return from fresh processes.
     */
    @Test(.enabled(if: managedHTTPAppTestsEnabled))
    func `inspects grouped HTTP services across stop and restart`() async throws {
        try await HTTPAppFixture.runDirect { cli, _ in
            try await HTTPAppFixture.withProject(
                cli: cli, imageMayBeImported: false, mode: .prebuiltCompose
            ) { app in
                let setup = HTTPAppFixture.supportDirectory.appendingPathComponent("compose_pair.py").path
                let sibling = try await HTTPAppFixture.allocateManagedPort(cli, excluding: app.port)
                try await cli.sh("python3 -I \(HTTPAppFixture.quote(setup)) \(app.app) \(app.port) \(sibling)")
                let siblingURL = "http://\(app.httpHost):\(sibling)/ready"
                try await app.deploy(cli)
                let first = try await runningInstances(cli, app, siblingURL)
                let firstPIDs = try await snapshot(cli, app, state: "running")

                try await app.stop(cli, expectedVersion: nil)
                try await cli.sh("rc=0; curl --noproxy '*' --silent --max-time 2 \(HTTPAppFixture.quote(siblingURL)) || rc=$?; test \"$rc\" = 7")
                _ = try await snapshot(cli, app, state: "stopped")

                try await app.start(cli)
                let next = try await runningInstances(cli, app, siblingURL)
                let nextPIDs = try await snapshot(cli, app, state: "running")
                #expect(first.isDisjoint(with: next))
                #expect(firstPIDs.isDisjoint(with: nextPIDs))
            }
        }
    }

    private func runningInstances(
        _ cli: WendyE2ESession, _ app: HTTPAppFixture, _ siblingURL: String
    ) async throws -> Set<UUID> {
        let web = try await app.response(cli)
        let sibling = try await app.response(cli, endpoint: siblingURL, expectedVersion: "sibling-v1")
        let ids = try [web, sibling].map { try #require(UUID(uuidString: $0.instance)) }
        try #require(Set(ids).count == 2)
        try await app.requireState(cli, "RUNNING", expectedVersion: nil)
        return Set(ids)
    }

    private func snapshot(
        _ cli: WendyE2ESession, _ app: HTTPAppFixture, state: String
    ) async throws -> Set<Int> {
        let script = HTTPAppFixture.supportDirectory.appendingPathComponent("inspect_top.py").path
        let inspect = "python3 -I \(HTTPAppFixture.quote(script)) \(app.app) \(state)"
        try await cli.sh("\(inspect) before > \(app.app)/kernel-before.json && cat \(app.app)/kernel-before.json")
        for json in [true, false] {
            let file = app.app + (json ? "/top.json" : "/top.txt")
            let capture = """
                rc=0
                timeout -k 2 15 \(app.command(json: json)) device top > \(file) || rc=$?
                cat \(file) && exit "$rc"
                """
            try await cli.sh(capture) { result in
                try result.requireSuccess()
                let expectedStderr = json ? "" : "Hint: connected without mTLS. Run 'wendy device setup' to provision this device.\n"
                #expect(result.stderr == expectedStderr)
            }
        }
        struct Kernel: Decodable {
            struct Service: Decodable { let pid: Int }
            let services: [String: Service]
        }
        return try await cli.sh("\(inspect) after") { result in
            try result.requireSuccess()
            let facts = try JSONDecoder().decode(Kernel.self, from: Data(result.stdout.utf8))
            return Set(facts.services.values.map(\.pid))
        }
    }
}
