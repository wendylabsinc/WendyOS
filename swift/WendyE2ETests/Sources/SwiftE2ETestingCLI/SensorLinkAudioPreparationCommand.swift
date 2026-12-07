import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct SensorLinkAudioPreparationCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "sensorlink-audio-prepare",
        abstract: "Build SensorLink audio fixture tests and mutation controls.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Existing private output directory owned by the fixture.")
    var outputDirectory: String

    func run() async throws {
        let environment = ProcessInfo.processInfo.environment
        guard environment["GITHUB_ACTIONS"] == "true",
            environment["RUNNER_ENVIRONMENT"] == "github-hosted",
            SensorLinkAudioPreparation.isLinux,
            !SensorLinkAudioPreparation.isRoot
        else {
            throw SensorLinkAudioPreparation.Failure.invalid(
                "preparation requires the hosted Linux runner as its ordinary user"
            )
        }

        let repository = URL(
            fileURLWithPath: FileManager.default.currentDirectoryPath,
            isDirectory: true
        ).standardizedFileURL
        let output = URL(fileURLWithPath: outputDirectory, isDirectory: true).standardizedFileURL
        guard let go = SensorLinkAudioPreparation.executable(named: "go") else {
            throw SensorLinkAudioPreparation.Failure.missingTool("go")
        }
        let builds = try SensorLinkAudioPreparation.prepare(
            repository: repository,
            output: output
        )

        for build in builds {
            let log = output.appendingPathComponent("\(build.name)-build.log")
            let status = try await Go2OwnedCommand.execute(
                command: [go.path] + build.arguments,
                timeoutSeconds: 600,
                log: log
            )
            try SensorLinkAudioPreparation.printLog(log)
            guard status == 0 else {
                throw SensorLinkAudioPreparation.Failure.commandFailed(
                    "go \(build.arguments.joined(separator: " "))",
                    status
                )
            }
        }

        print("Prepared all SensorLink audio test binaries in \(output.path)")
    }
}

struct SensorLinkAudioBuild {
    let name: String
    let arguments: [String]
}

enum SensorLinkAudioPreparation {
    private struct Replacement {
        let before: String
        let after: String
        let expectedOccurrences: Int
        let firstOnly: Bool

        init(
            before: String,
            after: String,
            expectedOccurrences: Int = 1,
            firstOnly: Bool = false
        ) {
            self.before = before
            self.after = after
            self.expectedOccurrences = expectedOccurrences
            self.firstOnly = firstOnly
        }
    }

    private struct Mutation {
        let name: String
        let sourcePath: String
        let replacements: [Replacement]
    }

    enum Failure: Error, LocalizedError {
        case invalid(String)
        case missingTool(String)
        case commandFailed(String, Int32)
        case systemCall(String, Int32)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .missingTool(let name): "required fixture tool is unavailable: \(name)"
            case .commandFailed(let name, let status): "\(name) failed (\(status))"
            case .systemCall(let operation, let code): "\(operation) failed: errno \(code)"
            }
        }
    }

    private static let servicePath = "go/internal/agent/services/audio_service.go"
    private static let serviceEarly = "if src, ok := sensorLinkCaptureSource(deviceID); ok {"
    private static let serviceSubdevice =
        "return captureSource{alsaDevice: fmt.Sprintf(\"plughw:%d,%d,%d\", card, device, sub)}, true"
    private static let litePath = "go/internal/agent/mcusource/supervisor.go"

    private static let mutations = [
        Mutation(
            name: "pipewire-only",
            sourcePath: servicePath,
            replacements: [
                Replacement(
                    before: serviceEarly,
                    after: "if src, ok := sensorLinkCaptureSource(deviceID); false && ok {",
                    expectedOccurrences: 2,
                    firstOnly: true
                )
            ]
        ),
        Mutation(
            name: "crossed-microphones",
            sourcePath: servicePath,
            replacements: [
                Replacement(
                    before: serviceSubdevice,
                    after:
                        "return captureSource{alsaDevice: fmt.Sprintf(\"plughw:%d,%d,%d\", card, device, (sub+1)%2)}, true"
                )
            ]
        ),
        Mutation(
            name: "lite-combined-budget",
            sourcePath: litePath,
            replacements: [
                Replacement(
                    before:
                        "if connector, ok := tr.(interface{ Connect(context.Context) error }); ok {",
                    after:
                        "if connector, ok := tr.(interface{ Connect(context.Context) error }); false && ok {"
                )
            ]
        ),
        Mutation(
            name: "lite-wrong-channel",
            sourcePath: litePath,
            replacements: [
                Replacement(
                    before: "} else if aw := audioWriters[f.ChannelID]; aw != nil {",
                    after: "} else if aw := audioWriters[f.ChannelID+1]; aw != nil {"
                )
            ]
        ),
        Mutation(
            name: "lite-no-pcm",
            sourcePath: litePath,
            replacements: [
                Replacement(before: "aw.WritePCM(f.Payload)", after: "aw.WritePCM(nil)")
            ]
        ),
    ]

    private static let maximumLogBytes = 16 * 1024 * 1024

    static var isLinux: Bool {
        #if os(Linux)
            true
        #else
            false
        #endif
    }

    static var isRoot: Bool {
        #if os(Linux)
            Glibc.geteuid() == 0
        #elseif os(macOS)
            Darwin.geteuid() == 0
        #else
            false
        #endif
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

    static func prepare(repository: URL, output: URL) throws -> [SensorLinkAudioBuild] {
        let root = repository.standardizedFileURL
        let destination = output.standardizedFileURL
        try requireDirectory(root, isPrivate: false)
        try requireDirectory(destination, isPrivate: true)
        guard root.resolvingSymlinksInPath() == root,
            destination.resolvingSymlinksInPath() == destination,
            root != destination,
            !isDescendant(destination, of: root)
        else {
            throw Failure.invalid(
                "repository and private output directory must be separate real directories"
            )
        }
        let artifactNames =
            mutations.flatMap { ["\($0.name).go", "\($0.name).json"] }
            + [
                "services.test", "pipewire-only.test", "crossed-microphones.test",
                "lite-microphone.test", "lite-combined-budget.test", "lite-wrong-channel.test",
                "lite-no-pcm.test",
            ]
            + (buildSpecifications(output: destination).map { "\($0.name)-build.log" })
        guard artifactNames.allSatisfy({ !pathExists(destination.appendingPathComponent($0)) })
        else {
            throw Failure.invalid("refusing to overwrite an existing SensorLink audio artifact")
        }

        // Validate every exact source site before writing any staged files.
        let staged = try mutations.map { mutation -> (Mutation, URL, String) in
            let source = root.appendingPathComponent(mutation.sourcePath).standardizedFileURL
            guard source.resolvingSymlinksInPath() == source,
                isDescendant(source, of: root),
                isRegularFile(source)
            else {
                throw Failure.invalid(
                    "mutation source is not a regular checkout file: \(mutation.sourcePath)"
                )
            }
            let original = try String(contentsOf: source, encoding: .utf8)
            var result = original
            for replacement in mutation.replacements {
                guard
                    occurrences(of: replacement.before, in: result)
                        == replacement.expectedOccurrences
                else {
                    throw Failure.invalid("mutation site changed: \(mutation.sourcePath)")
                }
                if replacement.firstOnly {
                    guard let range = result.range(of: replacement.before) else {
                        throw Failure.invalid("mutation site changed: \(mutation.sourcePath)")
                    }
                    result.replaceSubrange(range, with: replacement.after)
                } else {
                    result = result.replacingOccurrences(
                        of: replacement.before,
                        with: replacement.after
                    )
                }
            }
            return (mutation, source, result)
        }

        var overlays: [String: [String: String]] = [:]
        for (mutation, source, replacement) in staged {
            let stagedSource = destination.appendingPathComponent("\(mutation.name).go")
            try writeExclusive(Data(replacement.utf8), to: stagedSource)
            overlays[mutation.name] = [source.path: stagedSource.path]
        }
        for (name, replacement) in overlays {
            let overlay = destination.appendingPathComponent("\(name).json")
            let data =
                try JSONSerialization.data(
                    withJSONObject: ["Replace": replacement],
                    options: [.sortedKeys]
                ) + Data([0x0a])
            try writeExclusive(data, to: overlay)
        }

        return buildSpecifications(output: destination)
    }

    static func buildSpecifications(output: URL) -> [SensorLinkAudioBuild] {
        let services = "./go/internal/agent/services"
        let mcuSource = "./go/internal/agent/mcusource"
        var builds = [
            SensorLinkAudioBuild(
                name: "services",
                arguments: [
                    "test", "-race", "-c", "-o",
                    output.appendingPathComponent("services.test").path, services,
                ]
            )
        ]
        for control in ["pipewire-only", "crossed-microphones"] {
            builds.append(
                SensorLinkAudioBuild(
                    name: control,
                    arguments: [
                        "test", "-race", "-overlay",
                        output.appendingPathComponent("\(control).json").path,
                        "-c", "-o", output.appendingPathComponent("\(control).test").path, services,
                    ]
                )
            )
        }
        builds.append(
            SensorLinkAudioBuild(
                name: "lite-microphone",
                arguments: [
                    "test", "-race", "-c", "-o",
                    output.appendingPathComponent("lite-microphone.test").path, mcuSource,
                ]
            )
        )
        for control in ["lite-combined-budget", "lite-wrong-channel", "lite-no-pcm"] {
            builds.append(
                SensorLinkAudioBuild(
                    name: control,
                    arguments: [
                        "test", "-race", "-overlay",
                        output.appendingPathComponent("\(control).json").path,
                        "-c", "-o", output.appendingPathComponent("\(control).test").path,
                        mcuSource,
                    ]
                )
            )
        }
        return builds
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

    static func printLog(_ url: URL) throws {
        guard isRegularFile(url) else { throw Failure.invalid("build log is not a regular file") }
        var info = stat()
        guard lstat(url.path, &info) == 0, info.st_size <= maximumLogBytes else {
            throw Failure.invalid("build log exceeds the 16 MiB limit")
        }
        FileHandle.standardOutput.write(Data(try String(contentsOf: url, encoding: .utf8).utf8))
    }

    private static func requireDirectory(_ url: URL, isPrivate: Bool) throws {
        var info = stat()
        guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFDIR,
            !isPrivate || (info.st_mode & 0o077) == 0
        else {
            throw Failure.invalid(
                isPrivate
                    ? "output must be an existing private real directory"
                    : "repository must be a real directory"
            )
        }
    }

    private static func pathExists(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 || errno != ENOENT
    }

    private static func isRegularFile(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFREG
    }

    private static func isDescendant(_ child: URL, of parent: URL) -> Bool {
        child.path.hasPrefix(parent.path.hasSuffix("/") ? parent.path : parent.path + "/")
    }

    private static func occurrences(of needle: String, in text: String) -> Int {
        guard !needle.isEmpty else { return 0 }
        return text.components(separatedBy: needle).count - 1
    }

    private static func writeExclusive(_ data: Data, to url: URL) throws {
        #if os(Linux) || os(macOS)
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
        #else
            throw Failure.invalid("fixture staging requires POSIX file creation")
        #endif
    }
}
