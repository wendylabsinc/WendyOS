import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsFleetLeaseFileTests {
    /** Local file decision only. No Cloud/fleet restore is simulated or credited. */
    @Test
    func `keeps lease presence independent from content and restore validation`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await cli.sh("printf 'unrelated control' > control")
            for (setup, expected) in [
                ("true", false),
                ("touch fleet-lease.json", true),
                ("printf 'invalid JSON' > fleet-lease.json", true),
                (
                    "printf 'unreadable content' > fleet-lease.json && chmod 000 fleet-lease.json",
                    true
                ),
                ("mkdir fleet-lease.json", false),
                ("mkfifo fleet-lease.json", false),
                ("ln -s control fleet-lease.json", true),
                ("ln -s missing fleet-lease.json", false),
            ] {
                let prepared = try await cli.run(
                    executable: "/bin/sh",
                    arguments: ["-c", "rm -rf fleet-lease.json && " + setup],
                    timeoutSeconds: 5
                )
                try prepared.requireSuccess()
                let old = try await cli.run(
                    executable: "/bin/sh",
                    arguments: ["-c", "test -f fleet-lease.json"],
                    timeoutSeconds: 5
                )
                let observed = try AppsDeploymentFixture.hasFleetLeaseFile(cli)
                #expect(observed == old.status.isSuccess)
                #expect(observed == expected)
            }
            let control = try AppsFixtureFiles.withRoot(cli) { try $0.read("control") }
            #expect(String(decoding: control, as: UTF8.self) == "unrelated control")
            // A regular but malformed lease must not be mistaken for absence.
            // The unchanged conditional calls the real Go restore, which may fail.
            try await cli.sh("rm fleet-lease.json && printf broken > fleet-lease.json")
            #expect(try AppsDeploymentFixture.hasFleetLeaseFile(cli))
            #expect(
                try AppsFixtureFiles.withRoot(cli) { try $0.read("fleet-lease.json") }
                    == Data("broken".utf8)
            )
        }
    }
}
