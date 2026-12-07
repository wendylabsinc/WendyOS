#if os(Linux) || os(macOS)
    import ArgumentParser
    import Foundation
    import WendyE2ETesting

    #if os(Linux)
        import Glibc
    #elseif os(macOS)
        import Darwin
    #endif

    struct SourceRestartLoopbackCommand: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            commandName: "source-restart-loopback",
            abstract: "Run the hosted Linux source-restart regression and stale-address control.",
            shouldDisplay: false
        )

        @Option(name: .long, help: "Unique label retained by the parent fixture for cleanup.")
        var cameraLabel: String

        @Option(name: .long, help: "Existing private output directory owned by the parent fixture.")
        var outputDirectory: String

        @Flag(
            help: "Run the prepared test binaries as root under the Swift owned-process supervisor."
        )
        var executeTests = false

        func run() async throws {
            let repository = URL(
                fileURLWithPath: FileManager.default.currentDirectoryPath,
                isDirectory: true
            ).standardizedFileURL
            let output = URL(fileURLWithPath: outputDirectory, isDirectory: true)
                .standardizedFileURL
            try SourceRestartLoopback.validate(
                environment: ProcessInfo.processInfo.environment,
                effectiveUID: SourceRestartLoopback.effectiveUID,
                executeTests: executeTests,
                label: cameraLabel,
                repository: repository,
                output: output
            )

            if executeTests {
                try await runTests(output: output)
                return
            }

            try await checkElements(output: output)
            try SourceRestartLoopback.writeStartedMarker(in: output, label: cameraLabel)
            let mutation = try SourceRestartLoopback.prepareMutation(
                repository: repository,
                output: output
            )
            let normalBinary = output.appendingPathComponent("source-restart-normal.test")
            let mutatedBinary = output.appendingPathComponent("source-restart-stale-address.test")
            guard !SourceRestartLoopback.pathExists(normalBinary),
                !SourceRestartLoopback.pathExists(mutatedBinary)
            else {
                throw SourceRestartLoopback.Failure.invalid(
                    "refusing to overwrite an existing test binary"
                )
            }
            try await compile(binary: normalBinary, overlay: nil, output: output)
            try await compile(binary: mutatedBinary, overlay: mutation.overlay, output: output)
            print(
                "Prepared normal and stale-address source-restart test binaries in \(output.path)"
            )
        }

        private func checkElements(output: URL) async throws {
            for element in SourceRestartLoopback.requiredElements {
                let log = output.appendingPathComponent("source-restart-preflight-\(element).log")
                let status = try await run(
                    "gst-inspect-1.0",
                    arguments: [element],
                    timeoutSeconds: 15,
                    log: log
                )
                guard status == 0 else {
                    try printLog(log)
                    throw SourceRestartLoopback.Failure.commandFailed(
                        "gst-inspect-1.0 \(element)",
                        status
                    )
                }
            }
        }

        private func runTests(output: URL) async throws {
            guard try SourceRestartLoopback.startedMarkerMatches(in: output, label: cameraLabel)
            else {
                throw SourceRestartLoopback.Failure.invalid(
                    "prepared source-restart marker is missing or changed"
                )
            }
            let testName = SourceRestartLoopback.testName
            let normalLog = output.appendingPathComponent("source-restart-normal.log")
            let normalBinary = output.appendingPathComponent("source-restart-normal.test")
            guard SourceRestartLoopback.isRegularFile(normalBinary) else {
                throw SourceRestartLoopback.Failure.invalid(
                    "prepared normal source-restart test binary is missing"
                )
            }
            let normalStatus = try await runBinary(normalBinary, testName: testName, log: normalLog)
            try printLog(normalLog)
            guard normalStatus == 0,
                let normalText = try? SourceRestartLoopback.readLog(normalLog),
                SourceRestartLoopback.normalRunPassed(normalText)
            else {
                throw SourceRestartLoopback.Failure.invalidNormalResult(normalStatus)
            }

            let mutatedLog = output.appendingPathComponent("source-restart-stale-address.log")
            let mutatedBinary = output.appendingPathComponent("source-restart-stale-address.test")
            guard SourceRestartLoopback.isRegularFile(mutatedBinary) else {
                throw SourceRestartLoopback.Failure.invalid(
                    "prepared stale-address test binary is missing"
                )
            }
            let mutatedStatus = try await runBinary(
                mutatedBinary,
                testName: testName,
                log: mutatedLog
            )
            try printLog(mutatedLog)
            let mutatedText = try SourceRestartLoopback.readLog(mutatedLog)
            guard SourceRestartLoopback.staleAddressControlFailed(mutatedStatus, log: mutatedText)
            else {
                throw SourceRestartLoopback.Failure.invalidControlResult(mutatedStatus)
            }
        }

        private func compile(binary: URL, overlay: URL?, output: URL) async throws {
            var arguments = ["test", "-race"]
            if let overlay {
                arguments += ["-overlay", overlay.path]
            }
            arguments += ["-c", "-o", binary.path, "./go/internal/agent/mcusource"]
            let log = output.appendingPathComponent(
                overlay == nil
                    ? "source-restart-build-normal.log" : "source-restart-build-control.log"
            )
            let status = try await run("go", arguments: arguments, timeoutSeconds: 600, log: log)
            guard status == 0 else {
                try printLog(log)
                throw SourceRestartLoopback.Failure.commandFailed(
                    "go \(arguments.joined(separator: " "))",
                    status
                )
            }
        }

        private func run(
            _ name: String,
            arguments: [String],
            timeoutSeconds: Int,
            log: URL
        ) async throws -> Int32 {
            guard let executable = SourceRestartLoopback.executable(named: name) else {
                throw SourceRestartLoopback.Failure.missingTool(name)
            }
            return try await Go2OwnedCommand.execute(
                command: [executable.path] + arguments,
                timeoutSeconds: timeoutSeconds,
                log: log
            )
        }

        private func runBinary(_ binary: URL, testName: String, log: URL) async throws -> Int32 {
            do {
                let status = try await Go2OwnedCommand.execute(
                    command: [
                        binary.path,
                        "-test.run", "^\(testName)$",
                        "-test.v",
                        "-test.count=1",
                        "-test.timeout=0",
                    ],
                    timeoutSeconds: 45,
                    log: log
                )
                try SourceRestartLoopback.makeLogReadable(log)
                return status
            } catch {
                try? SourceRestartLoopback.makeLogReadable(log)
                throw error
            }
        }

        private func printLog(_ url: URL) throws {
            FileHandle.standardOutput.write(Data(try SourceRestartLoopback.readLog(url).utf8))
        }
    }

    enum SourceRestartLoopback {
        static let testName = "TestSourceRestartMovesBothKernelStreamsWithoutChangingIdentity"
        static let requiredElements = ["v4l2src", "jpegdec", "videoconvert", "fdsink"]
        private static let sourcePath = "go/internal/agent/mcusource/supervisor.go"
        private static let originalSite = "\t\t\tdialAddrs = resolved\n"
        private static let injectedSite =
            originalSite + "\t\t\taddr = resolved[0]\n\t\t\tpinned = true\n"
        private static let maximumLogBytes = 16 * 1024 * 1024

        static var effectiveUID: UInt32 {
            #if os(Linux)
                Glibc.geteuid()
            #elseif os(macOS)
                Darwin.geteuid()
            #else
                .max
            #endif
        }

        enum Failure: Error, LocalizedError {
            case invalid(String)
            case missingTool(String)
            case commandFailed(String, Int32)
            case invalidNormalResult(Int32)
            case invalidControlResult(Int32)
            case systemCall(String, Int32)

            var errorDescription: String? {
                switch self {
                case .invalid(let message): message
                case .missingTool(let name): "required fixture tool is unavailable: \(name)"
                case .commandFailed(let name, let status): "\(name) failed (\(status))"
                case .invalidNormalResult(let status):
                    "source-restart test did not pass (\(status))"
                case .invalidControlResult(let status):
                    "stale-source-address control did not fail as expected (\(status))"
                case .systemCall(let operation, let code): "\(operation) failed: errno \(code)"
                }
            }
        }

        static func validate(
            environment: [String: String],
            effectiveUID: UInt32,
            executeTests: Bool,
            label: String,
            repository: URL,
            output: URL
        ) throws {
            guard environment["GITHUB_ACTIONS"] == "true",
                environment["RUNNER_ENVIRONMENT"] == "github-hosted"
            else {
                throw Failure.invalid("requires the disposable GitHub-hosted Linux media runner")
            }
            #if os(Linux)
                guard (effectiveUID == 0) == executeTests else {
                    throw Failure.invalid(
                        executeTests
                            ? "the prepared tests must run as root"
                            : "prepare tests as the fixture user"
                    )
                }
                guard isValidLabel(label) else {
                    throw Failure.invalid(
                        "camera label must be 8–24 ASCII letters, digits, or hyphens"
                    )
                }
                guard repository.resolvingSymlinksInPath() == repository,
                    isRegularFile(repository.appendingPathComponent(sourcePath)),
                    isDirectory(output),
                    hasPrivatePermissions(output),
                    !isDescendant(output, of: repository)
                else {
                    throw Failure.invalid("repository or private output directory is not safe")
                }
                guard isDirectory(URL(fileURLWithPath: "/sys/module/snd_aloop")),
                    isDirectory(URL(fileURLWithPath: "/sys/module/v4l2loopback")),
                    isCharacterDevice(URL(fileURLWithPath: "/dev/v4l2loopback"))
                else {
                    throw Failure.invalid("both owned media modules must already be loaded")
                }
                let versionURL = URL(fileURLWithPath: "/sys/module/v4l2loopback/version")
                guard
                    try String(contentsOf: versionURL, encoding: .utf8).trimmingCharacters(
                        in: .whitespacesAndNewlines
                    )
                        == "0.15.4"
                else {
                    throw Failure.invalid("v4l2loopback version must be 0.15.4")
                }
                guard !pathExistsWithoutFollowingLinks(URL(fileURLWithPath: "/dev/video96")) else {
                    throw Failure.invalid("refusing to reuse an existing video96 node")
                }
                for tool in ["aplay", "arecord", "gst-launch-1.0", "gst-inspect-1.0"] {
                    guard executable(named: tool) != nil else { throw Failure.missingTool(tool) }
                }
                if !executeTests {
                    guard executable(named: "go") != nil else { throw Failure.missingTool("go") }
                } else {
                    guard environment["WENDY_SOURCE_RESTART_LOOPBACK"] == "1",
                        environment["WENDY_TEST_SOURCE_RESTART_LABEL"] == label
                    else {
                        throw Failure.invalid(
                            "root test environment does not match the prepared label"
                        )
                    }
                }
            #else
                throw Failure.invalid("requires the disposable GitHub-hosted Linux media runner")
            #endif
        }

        static func prepareMutation(
            repository: URL,
            output: URL
        ) throws -> (overlay: URL, replacement: URL) {
            let source = repository.appendingPathComponent(sourcePath).standardizedFileURL
            guard source.resolvingSymlinksInPath() == source, isRegularFile(source) else {
                throw Failure.invalid("source file is not a regular file: \(sourcePath)")
            }
            let original = try String(contentsOf: source, encoding: .utf8)
            let replacement = output.appendingPathComponent("source-restart-stale-address.go")
            let overlay = output.appendingPathComponent("source-restart-stale-address.json")
            try writeExclusive(Data(mutatedSource(original).utf8), to: replacement)
            let object = ["Replace": [source.path: replacement.path]]
            let overlayData =
                try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])
                + Data([0x0a])
            try writeExclusive(overlayData, to: overlay)
            return (overlay, replacement)
        }

        static func mutatedSource(_ original: String) throws -> String {
            guard occurrences(of: originalSite, in: original) == 1 else {
                throw Failure.invalid(
                    "source resolver no longer has exactly one expected address assignment"
                )
            }
            return original.replacingOccurrences(of: originalSite, with: injectedSite)
        }

        static func writeStartedMarker(in output: URL, label: String) throws {
            guard isValidLabel(label) else { throw Failure.invalid("invalid camera label") }
            try writeExclusive(
                Data((label + "\n").utf8),
                to: output.appendingPathComponent("source-restart-started")
            )
        }

        static func startedMarkerMatches(in output: URL, label: String) throws -> Bool {
            let marker = output.appendingPathComponent("source-restart-started")
            guard isRegularFile(marker) else { return false }
            return try String(contentsOf: marker, encoding: .utf8) == label + "\n"
        }

        static func makeLogReadable(_ url: URL) throws {
            guard isRegularFile(url), chmod(url.path, 0o644) == 0 else {
                throw Failure.systemCall("make test log readable", errno)
            }
        }

        static func isValidLabel(_ label: String) -> Bool {
            let bytes = Array(label.utf8)
            return (8...24).contains(bytes.count)
                && bytes.allSatisfy {
                    (0x30...0x39).contains($0) || (0x41...0x5a).contains($0)
                        || (0x61...0x7a).contains($0) || $0 == 0x2d
                }
        }

        static func normalRunPassed(_ log: String) -> Bool {
            let marker = "--- PASS: \(testName) "
            return log.contains(marker) && !log.contains("--- SKIP:") && !log.contains("--- FAIL:")
        }

        static func staleAddressControlFailed(_ status: Int32, log: String) -> Bool {
            status != 0 && log.contains("--- FAIL: \(testName) ")
                && log.contains("source restart did not reconnect both channels")
                && !log.contains("--- PASS: \(testName) ") && !log.contains("--- SKIP:")
        }

        static func readLog(_ url: URL) throws -> String {
            guard isRegularFile(url) else { throw Failure.invalid("log is not a regular file") }
            let values = try url.resourceValues(forKeys: [.fileSizeKey])
            guard let size = values.fileSize, size <= maximumLogBytes else {
                throw Failure.invalid("log exceeds the 16 MiB limit")
            }
            return try String(contentsOf: url, encoding: .utf8)
        }

        static func pathExists(_ url: URL) -> Bool {
            pathExistsWithoutFollowingLinks(url)
        }

        static func executable(named name: String) -> URL? {
            let path = ProcessInfo.processInfo.environment["PATH"] ?? ""
            for directory in path.split(separator: ":", omittingEmptySubsequences: false) {
                let candidate = URL(fileURLWithPath: String(directory), isDirectory: true)
                    .appendingPathComponent(name)
                if FileManager.default.isExecutableFile(atPath: candidate.path) { return candidate }
            }
            return nil
        }

        private static func occurrences(of needle: String, in text: String) -> Int {
            guard !needle.isEmpty else { return 0 }
            return text.components(separatedBy: needle).count - 1
        }

        private static func isDescendant(_ child: URL, of parent: URL) -> Bool {
            child.path.hasPrefix(parent.path.hasSuffix("/") ? parent.path : parent.path + "/")
        }

        static func isRegularFile(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFREG
        }

        private static func isDirectory(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFDIR
        }

        private static func hasPrivatePermissions(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & 0o077) == 0
        }

        private static func isCharacterDevice(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFCHR
        }

        private static func pathExistsWithoutFollowingLinks(_ url: URL) -> Bool {
            var info = stat()
            if lstat(url.path, &info) == 0 { return true }
            return errno != ENOENT
        }

        private static func writeExclusive(_ data: Data, to url: URL) throws {
            let descriptor = open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o600)
            guard descriptor >= 0 else {
                throw Failure.systemCall("create \(url.lastPathComponent)", errno)
            }
            let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
            do {
                try handle.write(contentsOf: data)
                try handle.close()
            } catch {
                try? handle.close()
                throw error
            }
        }
    }
#else
    import ArgumentParser

    struct SourceRestartLoopbackCommand: ParsableCommand {
        static let configuration = CommandConfiguration(
            commandName: "source-restart-loopback",
            abstract: "Run the hosted Linux source-restart regression and stale-address control.",
            shouldDisplay: false
        )

        func run() throws {
            throw ValidationError("source-restart-loopback requires Linux")
        }
    }
#endif
