import Foundation
import Testing
import WendyE2ETesting

@Suite(
    .serialized,
    .enabled(
        if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows
            && WendyE2EEnvironment.isolation == .perTest,
        "Requires a local POSIX CLI and per-test project isolation"
    )
)
struct `'wendy app publish'` {
    /**
     A local project cannot publish under a different app id. Refusal occurs
     before Cloud authentication, image building or upload.
     */
    @Test
    func `refuses an app id that differs from the project`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let directory = try #require(cli.workingDirectory)
            let project = URL(fileURLWithPath: directory).appendingPathComponent("wendy.json")
            try FileManager.default.createDirectory(
                at: project.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try Data(#"{"appId":"sh.wendy.e2e.original","env":{}}"#.utf8).write(to: project)
            try await cli.sh("wendy app publish --app sh.wendy.e2e.other --tag 1.0.0 </dev/null") {
                result in
                #expect(result.status.isFailure)
                #expect(result.stdout.isEmpty)
                #expect(
                    result.readableStderr.contains(
                        "--app must match appId in wendy.json (sh.wendy.e2e.original)"
                    )
                )
            }
        }
    }

    /**
     An invalid requiredEnv definition is rejected before upload. Required
     names must exist in env; an invalid project must never become a release.
     */
    @Test
    func `validates required settings before publishing`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let directory = try #require(cli.workingDirectory)
            let project = URL(fileURLWithPath: directory).appendingPathComponent("wendy.json")
            try FileManager.default.createDirectory(
                at: project.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try Data(#"{"appId":"sh.wendy.e2e.invalid","env":{},"requiredEnv":["MISSING"]}"#.utf8)
                .write(to: project)
            try await cli.sh("wendy app publish --tag 1.0.0 </dev/null") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout.isEmpty)
                #expect(
                    result.readableStderr.contains(
                        #"wendy.json: requiredEnv: "MISSING" is not in env"#
                    )
                )
            }
        }
    }

    /**
     The current release path accepts one container app. A project declaring
     several services refuses before authentication, building or upload and
     explains how to split it into separately deployable apps.
     */
    @Test
    func `refuses unsupported multi-service projects before uploading`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            let directory = try #require(cli.workingDirectory)
            let project = URL(fileURLWithPath: directory).appendingPathComponent("wendy.json")
            try FileManager.default.createDirectory(
                at: project.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try Data(
                #"{"appId":"sh.wendy.e2e.multi","services":{"api":{"context":"."},"worker":{"context":"."}}}"#
                    .utf8
            ).write(to: project)
            try await cli.sh("wendy app publish --tag 1.0.0 </dev/null") { result in
                #expect(result.status.isFailure)
                #expect(result.stdout.isEmpty)
                #expect(result.readableStderr.contains("several services cannot be deployed yet"))
            }
        }
    }
}
