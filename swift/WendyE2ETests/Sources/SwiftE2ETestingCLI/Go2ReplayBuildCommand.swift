import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2ReplayBuildCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-replay-build",
        abstract: "Build and fingerprint the Go2 replay inputs.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Reviewed WendyOS checkout root.")
    var repository: String

    @Option(name: .long, help: "Existing private output directory for this replay.")
    var output: String

    mutating func run() async throws {
        let evidence = try await Go2ReplayBuild.prepare(
            repository: URL(fileURLWithPath: repository, isDirectory: true),
            output: URL(fileURLWithPath: output, isDirectory: true),
            processDirectory: URL(
                fileURLWithPath: FileManager.default.currentDirectoryPath,
                isDirectory: true
            ),
            runCommand: { command, timeout, log in
                try await Go2OwnedCommand.execute(
                    command: command,
                    timeoutSeconds: timeout,
                    log: log
                )
            }
        )
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        var data = try encoder.encode(evidence)
        data.append(0x0a)
        FileHandle.standardOutput.write(data)
    }
}

struct Go2ReplayBuildEvidence: Codable, Equatable {
    let replaySourceCommit: String
    let binarySHA256: [String: String]
    let sourceHashes: [String: String]
    let mutations: [MediaSourceMutationReceipt]

    private enum CodingKeys: String, CodingKey {
        case replaySourceCommit = "replay_source_commit"
        case binarySHA256 = "binary_sha256"
        case sourceHashes = "source_hashes"
        case mutations
    }
}

enum Go2ReplayBuild {
    enum Failure: Error, LocalizedError {
        case invalid(String)
        case commandFailed(String, Int32)
        case systemCall(String, Int32)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .commandFailed(let command, let status):
                "command failed (\(status)): \(command)"
            case .systemCall(let operation, let code): "\(operation) failed: errno \(code)"
            }
        }
    }

    typealias CommandRunner = @Sendable ([String], Int, URL) async throws -> Int32

    static let sourcePaths = [
        ".github/scripts/test-go2-h264-loopback.sh",
        ".github/scripts/run-go2-recorded-kernel.sh",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/SwiftE2ETestingCLI.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2OwnedCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2RecordedReplaySupervisorCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayMutationsCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayResultCommand.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2ReplayBuildCommandTests.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayBuildCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayPreflightCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayCaseCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2RecordedReplayRunCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayRecoveryCommand.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2OwnedCommandTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2RawCDRRecorderTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2ReplayMutationsTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2ReplayPreflightTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2ReplayCaseTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2RecordedReplayRunTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2ReplayRecoveryTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2ReplayResultTests.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2RecordingArchiveCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2RecordingArchiveContract.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2CameraRehearsalPlan.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayAdmission.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayAdmissionCommand.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2ReplayCameraCleanup.swift",
        "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/Go2CameraCleanupCommand.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2ReplayAdmissionTests.swift",
        "swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/Go2CameraCleanupTests.swift",
        "go/internal/testfixture/go2video/admission.go",
        "go/internal/testfixture/go2video/recorded.go",
        "go/internal/agent/containerd/go2_h264_loopback_linux_test.go",
        "go/internal/agent/services/go2_h264_capture_linux_test.go",
    ]

    static func prepare(
        repository: URL,
        output: URL,
        processDirectory: URL,
        runCommand: CommandRunner
    ) async throws -> Go2ReplayBuildEvidence {
        let root = repository.standardizedFileURL.resolvingSymlinksInPath()
        let currentDirectory = processDirectory.standardizedFileURL.resolvingSymlinksInPath()
        let destination = output.standardizedFileURL
        try requireDirectory(root, isPrivate: false)
        try requireDirectory(destination, isPrivate: true)
        guard currentDirectory == root else {
            throw Failure.invalid("replay commands must run from the reviewed checkout root")
        }
        guard destination.resolvingSymlinksInPath() == destination,
            !isDescendant(destination, of: root), destination != root
        else {
            throw Failure.invalid("replay output must be outside the reviewed checkout")
        }

        var commandNumber = 0
        func run(_ arguments: [String], timeout: Int) async throws -> String {
            commandNumber += 1
            let log = destination.appendingPathComponent(
                String(format: "build-command-%02d.log", commandNumber)
            )
            let status = try await runCommand(arguments, timeout, log)
            guard status == 0 else {
                throw Failure.commandFailed(arguments.joined(separator: " "), status)
            }
            return try String(contentsOf: log, encoding: .utf8)
        }

        let status = try await run(
            ["git", "status", "--porcelain", "--untracked-files=all"],
            timeout: 30
        )
        guard status.isEmpty else {
            throw Failure.invalid("replay requires a clean reviewed checkout")
        }
        let commit = try await run(["git", "rev-parse", "HEAD"], timeout: 30)
            .trimmingCharacters(in: .whitespacesAndNewlines)
        guard commit.range(of: #"^[a-f0-9]{40}$"#, options: .regularExpression) != nil else {
            throw Failure.invalid("could not read the reviewed source commit")
        }

        var binaries: [String: String] = [:]
        for (name, package) in [("capture", "services"), ("normal", "containerd")] {
            let binary = destination.appendingPathComponent("\(name).test")
            _ = try await run(
                [
                    "env", "CGO_ENABLED=0", "go", "test", "-tags", "regression_go2_h264",
                    "-c", "./go/internal/agent/\(package)", "-o", binary.path,
                ],
                timeout: 600
            )
            binaries[binary.lastPathComponent] = try hashRegularFile(binary)
        }

        let mutations = try MediaSourceMutations.prepare(
            repository: root,
            output: destination,
            suite: "go2"
        )
        for mutation in mutations {
            let overlay = destination.appendingPathComponent("\(mutation.name).json")
            let binary = destination.appendingPathComponent("\(mutation.name).test")
            _ = try await run(
                [
                    "env", "CGO_ENABLED=0", "go", "test", "-tags", "regression_go2_h264",
                    "-overlay", overlay.path, "-c", "./go/internal/agent/containerd", "-o",
                    binary.path,
                ],
                timeout: 600
            )
            binaries[binary.lastPathComponent] = try hashRegularFile(binary)
        }

        var paths = sourcePaths
        paths.append(contentsOf: mutations.flatMap(\.sourcePaths))
        var hashes: [String: String] = [:]
        for path in Set(paths).sorted() {
            let file = root.appendingPathComponent(path)
            hashes[path] = try hashRegularFile(file)
        }

        return Go2ReplayBuildEvidence(
            replaySourceCommit: commit,
            binarySHA256: binaries,
            sourceHashes: hashes,
            mutations: mutations
        )
    }

    private static func requireDirectory(_ url: URL, isPrivate: Bool) throws {
        var info = stat()
        guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFDIR,
            !isPrivate || (info.st_mode & 0o077) == 0
        else {
            throw Failure.invalid(
                isPrivate
                    ? "output must be an existing private directory"
                    : "repository must be a real directory"
            )
        }
    }

    private static func isDescendant(_ child: URL, of parent: URL) -> Bool {
        child.path.hasPrefix(parent.path.hasSuffix("/") ? parent.path : parent.path + "/")
    }

    private static func hashRegularFile(_ url: URL) throws -> String {
        let descriptor = open(url.path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC)
        guard descriptor >= 0 else { throw Failure.systemCall("open build output", errno) }
        defer { _ = close(descriptor) }
        var info = stat()
        guard fstat(descriptor, &info) == 0 else {
            throw Failure.systemCall("stat build output", errno)
        }
        guard (info.st_mode & S_IFMT) == S_IFREG, info.st_size > 0 else {
            throw Failure.invalid("Go test output must be a non-empty regular file")
        }
        let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: false)
        let data = try handle.readToEnd() ?? Data()
        return try Go2RecordingArchiveContract.sha256(data)
    }
}
