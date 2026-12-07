import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct SensorLinkAudioRunCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "sensorlink-audio-run",
        abstract: "Run one bounded SensorLink audio test and verify its result.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Prepared Go test binary inside the fixture output directory.")
    var binary: String

    @Option(name: .long, help: "Exact Go test name to run.")
    var testName: String

    @Option(name: .long, help: "New result log inside the fixture output directory.")
    var log: String

    @Option(name: .long, help: "Existing private fixture output directory.")
    var outputDirectory: String

    @Option(
        name: .long,
        parsing: .upToNextOption,
        help: "Expected diagnostic substring; repeat for alternatives."
    )
    var expectedDiagnostic: [String] = []

    @Flag(help: "Require this mutation control to fail for an expected diagnostic.")
    var expectFailure = false

    func run() async throws {
        let environment = ProcessInfo.processInfo.environment
        let output = URL(fileURLWithPath: outputDirectory, isDirectory: true).standardizedFileURL
        let binary = URL(fileURLWithPath: binary).standardizedFileURL
        let log = URL(fileURLWithPath: log).standardizedFileURL
        try SensorLinkAudioRun.validate(
            environment: environment,
            effectiveUID: SensorLinkAudioRun.effectiveUID,
            binary: binary,
            expectedFailure: expectFailure,
            expectedDiagnostics: expectedDiagnostic,
            log: log,
            output: output,
            testName: testName
        )

        let status: Int32
        do {
            status = try await Go2OwnedCommand.execute(
                command: [binary.path] + SensorLinkAudioRun.testArguments(testName: testName),
                timeoutSeconds: 60,
                log: log
            )
        } catch {
            try? SensorLinkAudioRun.makeLogReadable(log)
            throw error
        }
        try SensorLinkAudioRun.makeLogReadable(log)
        let text = try SensorLinkAudioRun.readLog(log)
        FileHandle.standardOutput.write(Data(text.utf8))

        let accepted =
            expectFailure
            ? SensorLinkAudioRun.expectedFailure(
                status: status,
                log: text,
                testName: testName,
                diagnostics: expectedDiagnostic
            )
            : SensorLinkAudioRun.normalPass(status: status, log: text, testName: testName)
        guard accepted else {
            throw SensorLinkAudioRun.Failure.unexpectedResult(status, testName)
        }
    }
}

enum SensorLinkAudioRun {
    enum Failure: Error, LocalizedError {
        case invalid(String)
        case unexpectedResult(Int32, String)
        case systemCall(String, Int32)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .unexpectedResult(let status, let testName):
                "SensorLink audio test \(testName) returned an unexpected result (\(status))"
            case .systemCall(let operation, let code): "\(operation) failed: errno \(code)"
            }
        }
    }

    static var effectiveUID: UInt32 {
        #if os(Linux)
            Glibc.geteuid()
        #elseif os(macOS)
            Darwin.geteuid()
        #else
            .max
        #endif
    }

    static func validate(
        environment: [String: String],
        effectiveUID: UInt32,
        binary: URL,
        expectedFailure: Bool,
        expectedDiagnostics: [String],
        log: URL,
        output: URL,
        testName: String
    ) throws {
        guard environment["GITHUB_ACTIONS"] == "true",
            environment["RUNNER_ENVIRONMENT"] == "github-hosted",
            environment["WENDY_SENSORLINK_AUDIO_LOOPBACK"] == "1",
            effectiveUID == 0
        else {
            throw Failure.invalid(
                "test execution requires the admitted hosted Linux fixture as root"
            )
        }
        guard isLinux, isValidTestName(testName),
            validExpectedDiagnostics(
                expectFailure: expectedFailure,
                diagnostics: expectedDiagnostics
            )
        else {
            throw Failure.invalid("invalid platform, test name, or expected-result options")
        }
        try requireDirectory(output, isPrivate: true)
        guard output.resolvingSymlinksInPath() == output,
            isDirectChild(binary, of: output), isRegularFile(binary),
            FileManager.default.isExecutableFile(atPath: binary.path),
            isDirectChild(log, of: output), !pathExists(log)
        else {
            throw Failure.invalid("binary or log is not a safe fixture output file")
        }
        guard let runtimePath = environment["WENDY_TEST_PIPEWIRE_RUNTIME"],
            runtimePath.hasPrefix("/"),
            !runtimePath.utf8.contains(0)
        else {
            throw Failure.invalid("private PipeWire runtime is missing")
        }
        let runtimeDirectory = URL(fileURLWithPath: runtimePath, isDirectory: true)
            .standardizedFileURL
        guard runtimeDirectory.resolvingSymlinksInPath() == runtimeDirectory,
            isDirectory(runtimeDirectory), runtimeDirectory != output,
            !isDescendant(runtimeDirectory, of: output),
            !isDescendant(output, of: runtimeDirectory)
        else {
            throw Failure.invalid("private PipeWire runtime is not a real directory")
        }
    }

    static func testArguments(testName: String) -> [String] {
        [
            "-test.run", "^\(testName)$", "-test.v", "-test.count=1", "-test.timeout=0",
        ]
    }

    static func validExpectedDiagnostics(expectFailure: Bool, diagnostics: [String]) -> Bool {
        if expectFailure {
            return !diagnostics.isEmpty && diagnostics.allSatisfy { !$0.isEmpty }
        }
        return diagnostics.isEmpty
    }

    static func normalPass(status: Int32, log: String, testName: String) -> Bool {
        status == 0 && log.contains("--- PASS: \(testName) ")
            && !log.contains("--- SKIP:") && !log.contains("--- FAIL:")
    }

    static func expectedFailure(
        status: Int32,
        log: String,
        testName: String,
        diagnostics: [String]
    ) -> Bool {
        status != 0 && log.contains("--- FAIL: \(testName) ")
            && !log.contains("--- PASS: \(testName) ") && !log.contains("--- SKIP:")
            && diagnostics.contains(where: log.contains)
    }

    static func isValidTestName(_ name: String) -> Bool {
        let bytes = Array(name.utf8)
        return bytes.count > 4 && name.hasPrefix("Test")
            && bytes.allSatisfy {
                (0x30...0x39).contains($0) || (0x41...0x5a).contains($0)
                    || (0x61...0x7a).contains($0) || $0 == 0x5f
            }
    }

    static func makeLogReadable(_ url: URL) throws {
        guard isRegularFile(url), chmod(url.path, 0o644) == 0 else {
            throw Failure.systemCall("make test log readable", errno)
        }
    }

    private static let maximumLogBytes = 16 * 1024 * 1024

    static func readLog(_ url: URL) throws -> String {
        guard isRegularFile(url) else { throw Failure.invalid("test log is not a regular file") }
        var info = stat()
        guard lstat(url.path, &info) == 0, info.st_size <= maximumLogBytes else {
            throw Failure.invalid("test log exceeds the 16 MiB limit")
        }
        return try String(contentsOf: url, encoding: .utf8)
    }

    private static var isLinux: Bool {
        #if os(Linux)
            true
        #else
            false
        #endif
    }

    private static func requireDirectory(_ url: URL, isPrivate: Bool) throws {
        var info = stat()
        guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFDIR,
            !isPrivate || (info.st_mode & 0o077) == 0
        else {
            throw Failure.invalid(
                isPrivate
                    ? "output must be an existing private real directory"
                    : "invalid output directory"
            )
        }
    }

    private static func isDirectory(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFDIR
    }

    private static func isRegularFile(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFREG
    }

    private static func pathExists(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 || errno != ENOENT
    }

    private static func isDirectChild(_ child: URL, of parent: URL) -> Bool {
        child.deletingLastPathComponent() == parent
    }

    private static func isDescendant(_ child: URL, of parent: URL) -> Bool {
        child.path.hasPrefix(parent.path.hasSuffix("/") ? parent.path : parent.path + "/")
    }
}
