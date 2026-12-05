import Foundation
import Testing
import WendyE2ETesting

/// Local host controls only. Real gzip and tar, with no Docker, account or target.
@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os == .macOS))
struct AppsLayerCompressionTests {
    private enum Failure: Error { case changedBytes, wrongOutput, missingRefusal }

    /** Native argv produces the previous gzip bytes while preserving the original tar and unrelated files. */
    @Test
    func `compresses a real tar without shell redirection or deleting the input`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try (await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)).requireSuccess()
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.makeDirectory("layer directory 'literal'")
                try files.write(
                    Data((0..<65_537).map { UInt8(truncatingIfNeeded: $0) }),
                    to: "payload"
                )
                try files.write(Data("retained control".utf8), to: "control")
            }
            let directory = try #require(cli.workingDirectory) + "/layer directory 'literal'"
            let raw = directory + "/merged.tar"
            try
                (await cli.run(
                    executable: "/usr/bin/tar",
                    arguments: ["-cf", raw, "payload"],
                    timeoutSeconds: 10
                )).requireSuccess()
            let before = try AppsFixtureFiles.withRoot(cli) {
                try $0.read("layer directory 'literal'/merged.tar")
            }
            let compressed = try await AppsLargeLayoutFixture.compressLayer(
                cli,
                directory: directory
            )
            guard compressed == raw + ".gz" else { throw Failure.wrongOutput }
            let actual = try AppsFixtureFiles.withRoot(cli) {
                try $0.read("layer directory 'literal'/merged.tar.gz")
            }
            // Independent former tool mode; retain bytes only in RAM, not the
            // process transcript. This is a comparator, not fixture output.
            let prior = try await Self.bytes(cli, arguments: ["-n", "-1", "-c", raw])
            let inflated = try await Self.bytes(cli, arguments: ["-d", "-c", compressed])
            guard actual == prior, inflated == before else { throw Failure.changedBytes }
            try AppsFixtureFiles.withRoot(cli) { files in
                try #expect(try files.read("layer directory 'literal'/merged.tar") == before)
                try #expect(try files.read("control") == Data("retained control".utf8))
            }
            try
                (await cli.run(
                    executable: "/usr/bin/gzip",
                    arguments: ["-t", compressed],
                    timeoutSeconds: 10
                )).requireSuccess()
        }
    }

    /** A real command failure must stay a failure; no empty compressed output or successful receipt is fabricated. */
    @Test
    func `refuses a missing raw tar without writing an output`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try (await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)).requireSuccess()
            try AppsFixtureFiles.withRoot(cli) { try $0.makeDirectory("missing") }
            let directory = try #require(cli.workingDirectory) + "/missing"
            do {
                _ = try await AppsLargeLayoutFixture.compressLayer(cli, directory: directory)
                throw Failure.missingRefusal
            } catch AppsLargeLayoutFixture.Failure.toolFailed {}
            try AppsFixtureFiles.withRoot(cli) { files in
                try #expect(try !files.regularFileExists("missing/merged.tar"))
                try #expect(try !files.regularFileExists("missing/merged.tar.gz"))
            }
        }
    }

    /** The staging operation cannot overwrite an existing output or consume its source on refusal. */
    @Test
    func `refuses an existing compressed output and preserves both files`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try (await cli.run(executable: "/bin/pwd", timeoutSeconds: 5)).requireSuccess()
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.makeDirectory("occupied")
                try files.write(Data("original tar input".utf8), to: "occupied/merged.tar")
                try files.write(
                    Data("unrelated existing output".utf8),
                    to: "occupied/merged.tar.gz"
                )
            }
            let directory = try #require(cli.workingDirectory) + "/occupied"
            do {
                _ = try await AppsLargeLayoutFixture.compressLayer(cli, directory: directory)
                throw Failure.missingRefusal
            } catch AppsLargeLayoutFixture.Failure.toolFailed {}
            try AppsFixtureFiles.withRoot(cli) { files in
                try #expect(
                    try files.read("occupied/merged.tar") == Data("original tar input".utf8)
                )
                try #expect(
                    try files.read("occupied/merged.tar.gz")
                        == Data("unrelated existing output".utf8)
                )
            }
        }
    }

    private static func bytes(_ cli: WendyE2ESession, arguments: [String]) async throws -> Data {
        try await cli.withProcess(
            executable: "/usr/bin/gzip",
            arguments: arguments,
            timeoutSeconds: 10,
            transcriptLimit: 2 * 1_048_576,
            recording: .privateCommand
        ) { process in
            let status = try await process.wait(deadline: .now.advanced(by: .seconds(15)))
            guard !status.timedOut, status.signal == 0, status.isSuccess else {
                throw Failure.wrongOutput
            }
            return Data(try await process.stdoutSnapshot())
        }
    }
}
