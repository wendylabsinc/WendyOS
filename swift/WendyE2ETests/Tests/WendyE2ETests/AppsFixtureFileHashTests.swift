import Foundation
import Testing
import WendyE2ETesting

@Suite(.serialized, .enabled(if: WendyE2EMachine.cli.isLocal && WendyE2EMachine.cli.os != .windows))
struct AppsFixtureFileHashTests {
    /** Independent system SHA-256 covers exact bytes across multiple bounded native reads. */
    @Test
    func `hashes multichunk bytes with exact size and lowercase hex`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await Self.prepare(cli)
            let bytes = Data((0..<150_123).map { UInt8(truncatingIfNeeded: $0) })
            try AppsFixtureFiles.withRoot(cli) { try $0.write(bytes, to: "bytes.bin") }
            let expected = try await Self.systemDigest(cli, path: "bytes.bin")
            try AppsFixtureFiles.withRoot(cli) { files in
                let result = try files.sha256("bytes.bin", limit: Int64(bytes.count))
                #expect(result.hex == expected)
                #expect(result.hex.count == 64 && result.hex == result.hex.lowercased())
                #expect(result.size == Int64(bytes.count))
                let layer = try AppsOCIFixture.digest(files, path: "bytes.bin")
                #expect(layer.digest == "sha256:" + expected)
                #expect(layer.size == result.size)
                #expect(try files.read("bytes.bin") == bytes)
            }
        }
    }

    /** Zero bytes and exact-limit files work; negative or exceeded caller budgets do not. */
    @Test
    func `honors empty files and caller supplied byte boundaries`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await Self.prepare(cli)
            let bytes = Data(repeating: 0xa5, count: 65_537)
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.write(Data(), to: "empty")
                try files.write(bytes, to: "boundary")
            }
            let expectedEmpty = try await Self.systemDigest(cli, path: "empty")
            let expectedBoundary = try await Self.systemDigest(cli, path: "boundary")
            try AppsFixtureFiles.withRoot(cli) { files in
                let empty = try files.sha256("empty", limit: 0)
                #expect(empty.hex == expectedEmpty)
                #expect(
                    empty.hex == "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
                )
                #expect(empty.size == 0)
                #expect(try files.sha256("boundary", limit: 65_537).hex == expectedBoundary)
                let limits: [(String, Int64)] = [
                    ("empty", -1), ("boundary", 65_536), ("boundary", 0),
                ]
                for (path, limit) in limits {
                    #expect(throws: AppsFixtureFiles.Failure.tooLarge) {
                        try files.sha256(path, limit: limit)
                    }
                }
            }
        }
    }

    /** Missing/nonregular/linked content is refused without blocking or leaving the session root. */
    @Test
    func `retains regular file and descriptor path refusals`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await Self.prepare(cli)
            try AppsFixtureFiles.withRoot(cli) { files in
                try files.write(Data("control".utf8), to: "control")
                try files.makeDirectory("directory")
            }
            _ = try await AppsSmallLayoutFixture.tool(cli, "ln", ["-s", "control", "link"])
            _ = try await AppsSmallLayoutFixture.tool(
                cli,
                "ln",
                ["-s", "directory", "parent-link"]
            )
            _ = try await AppsSmallLayoutFixture.tool(cli, "mkfifo", ["blocked.fifo"])
            let start = ContinuousClock.now
            try AppsFixtureFiles.withRoot(cli) { files in
                for path in ["missing", "link", "parent-link/missing", "../control", "/etc/hosts"] {
                    #expect(throws: AppsFixtureFiles.Failure.unsafePath) {
                        try files.sha256(path, limit: 100)
                    }
                }
                for path in ["directory", "blocked.fifo"] {
                    #expect(throws: AppsFixtureFiles.Failure.notRegular) {
                        try files.sha256(path, limit: 100)
                    }
                }
                let control = try files.read("control")
                #expect(control == Data("control".utf8))
            }
            #expect(start.duration(to: .now) < .seconds(2))
        }
    }

    /** Cancellation is checked by the existing chunk reader rather than silently hashing onward. */
    @Test
    func `preserves cancellation between regular file chunks`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await Self.prepare(cli)
            try AppsFixtureFiles.withRoot(cli) {
                try $0.write(Data(repeating: 1, count: 150_123), to: "cancel.bin")
            }
            let task = Task {
                withUnsafeCurrentTask { $0?.cancel() }
                return try AppsFixtureFiles.withRoot(cli) {
                    try $0.sha256("cancel.bin", limit: 150_123)
                }
            }
            await #expect(throws: CancellationError.self) { try await task.value }
            let result = try await Self.systemDigest(cli, path: "cancel.bin")
            #expect(result.count == 64)
        }
    }

    /** The OCI wrapper retains its Layer shape, algorithm prefix and original one-GiB cap. */
    @Test
    func `keeps the existing OCI digest wrapper limit`() async throws {
        try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
            try await Self.prepare(cli)
            try AppsFixtureFiles.withRoot(cli) { files in
                // A sparse owned file tests metadata refusal without reading or allocating a GiB.
                try files.writeFile(to: "too-large", limit: 1_073_741_825) {
                    try $0.truncate(atOffset: 1_073_741_825)
                }
                #expect(throws: AppsFixtureFiles.Failure.tooLarge) {
                    try AppsOCIFixture.digest(files, path: "too-large")
                }
            }
        }
    }

    private static func prepare(_ cli: WendyE2ESession) async throws {
        // The normal session command materializes its isolated working directory.
        let result = try await cli.run(executable: "/bin/pwd", arguments: [], timeoutSeconds: 5)
        try result.requireSuccess()
    }

    private static func systemDigest(_ cli: WendyE2ESession, path: String) async throws -> String {
        #if os(macOS)
            let tool = "shasum"
            let arguments = ["-a", "256", path]
        #else
            let tool = "sha256sum"
            let arguments = [path]
        #endif
        let result = try await AppsSmallLayoutFixture.tool(cli, tool, arguments)
        let digest = try #require(result.split(whereSeparator: \.isWhitespace).first)
        try #require(digest.count == 64)
        return String(digest)
    }
}
