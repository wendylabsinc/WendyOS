import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsFleetLeaseFileTests {
    /** Local file decision only. No Cloud/fleet restore is simulated or credited. */
    @Test
    func `keeps lease presence independent from content and restore validation`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let ready = try await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)
            try ready.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) {
                try $0.write(Data("unrelated control".utf8), to: "control")
            }
            for (fixture, expected) in [
                ("missing", false),
                ("empty", true),
                ("invalid JSON", true),
                ("unreadable", true),
                ("directory", false),
                ("FIFO", false),
                ("regular-file link", true),
                ("dangling link", false),
            ] {
                let removed = try await cli.run(
                    executable: "/bin/rm",
                    arguments: ["-rf", "fleet-lease.json"],
                    timeoutSeconds: 5
                )
                try removed.requireSuccess()
                try AppsFixtureFiles.withRoot(cli) { files in
                    switch fixture {
                    case "missing", "FIFO", "regular-file link", "dangling link": break
                    case "empty": try files.ensureRegularFile("fleet-lease.json")
                    case "invalid JSON":
                        try files.write(Data("invalid JSON".utf8), to: "fleet-lease.json")
                    case "unreadable":
                        try files.write(Data("unreadable content".utf8), to: "fleet-lease.json")
                    case "directory":
                        try files.makeDirectory("fleet-lease.json", allowExisting: false)
                    default: throw AppsFixtureFiles.Failure.invalidSource
                    }
                }
                if fixture == "FIFO" || fixture == "unreadable" {
                    let prepared = try await cli.run(
                        executable: fixture == "FIFO" ? "/usr/bin/mkfifo" : "/bin/chmod",
                        arguments: fixture == "FIFO"
                            ? ["fleet-lease.json"] : ["000", "fleet-lease.json"],
                        timeoutSeconds: 5
                    )
                    try prepared.requireSuccess()
                }
                if fixture == "regular-file link" || fixture == "dangling link" {
                    // The shared plugin-link helper intentionally requires absolute
                    // targets. Retain these original relative-link inputs via ln.
                    let linked = try await cli.run(
                        executable: "/bin/ln",
                        arguments: [
                            "-s", fixture == "regular-file link" ? "control" : "missing",
                            "fleet-lease.json",
                        ],
                        timeoutSeconds: 5
                    )
                    try linked.requireSuccess()
                }
                let old = try await cli.run(
                    executable: "/bin/sh",
                    arguments: ["-c", "test -f fleet-lease.json"],
                    timeoutSeconds: 5
                )
                try #require(!old.timedOut)
                try #require(old.status.exitCode == 0 || old.status.exitCode == 1)
                let observed = try AppsDeploymentFixture.hasFleetLeaseFile(cli)
                #expect(observed == old.status.isSuccess)
                #expect(observed == expected)
            }
            let control = try AppsFixtureFiles.withRoot(cli) { try $0.read("control") }
            #expect(String(decoding: control, as: UTF8.self) == "unrelated control")
            // A regular but malformed lease must not be mistaken for absence.
            // The unchanged conditional calls the real Go restore, which may fail.
            let removedLink = try await cli.run(
                executable: "/bin/rm",
                arguments: ["fleet-lease.json"],
                timeoutSeconds: 5
            )
            try removedLink.requireSuccess()
            try AppsFixtureFiles.withRoot(cli) {
                try $0.write(Data("broken".utf8), to: "fleet-lease.json")
            }
            #expect(try AppsDeploymentFixture.hasFleetLeaseFile(cli))
            #expect(
                try AppsFixtureFiles.withRoot(cli) { try $0.read("fleet-lease.json") }
                    == Data("broken".utf8)
            )
        }
    }
}
