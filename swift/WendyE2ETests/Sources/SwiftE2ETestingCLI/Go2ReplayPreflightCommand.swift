import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct Go2ReplayPreflightCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-replay-preflight",
        abstract: "Check the disposable Go2 replay host prerequisites.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Which replay host checks to run.")
    var phase: Go2ReplayHostPreflight.Phase

    @Option(name: .long, help: "Existing private output directory for media probe logs.")
    var output: String?

    mutating func run() async throws {
        try await Self.execute(
            phase: phase,
            output: output.map { URL(fileURLWithPath: $0, isDirectory: true) }
        )
    }

    static func execute(
        phase: Go2ReplayHostPreflight.Phase,
        output: URL? = nil,
        overallLimitSeconds: Int? = nil
    ) async throws {
        #if os(Linux)
            let platform = "linux"
            let effectiveUID = Int(Glibc.geteuid())
        #elseif os(macOS)
            let platform = "macOS"
            let effectiveUID = Int(Darwin.geteuid())
        #else
            let platform = "unsupported"
            let effectiveUID = -1
        #endif

        try Go2ReplayHostPreflight.validateHost(platform: platform, effectiveUID: effectiveUID)

        switch phase {
        case .host:
            let environment = ProcessInfo.processInfo.environment
            let availableTools = Set(
                Go2ReplayHostPreflight.requiredTools.filter {
                    Self.isExecutable($0, in: environment)
                }
            )
            try Go2ReplayHostPreflight.validateTools(availableTools)
        case .media:
            let deadline = overallLimitSeconds.map {
                ContinuousClock.now.advanced(by: .seconds($0))
            }
            guard let output else {
                throw Go2ReplayHostPreflight.Failure.refused(
                    "media preflight requires an output directory for probe logs"
                )
            }
            let outputDirectory = output.standardizedFileURL
            try Self.requirePrivateDirectory(outputDirectory)
            let videoNodePresent = try Self.pathExistsWithoutFollowingLinks("/dev/video128")
            let loopbackControl = try Self.isCharacterDevice("/dev/v4l2loopback")
            let version = try String(
                contentsOfFile: "/sys/module/v4l2loopback/version",
                encoding: .utf8
            )
            .trimmingCharacters(in: .whitespacesAndNewlines)
            try Go2ReplayHostPreflight.validateMedia(
                videoNodePresent: videoNodePresent,
                loopbackControlIsCharacterDevice: loopbackControl,
                loopbackVersion: version
            )

            for (index, element) in Go2ReplayHostPreflight.requiredElements.enumerated() {
                let log = outputDirectory.appendingPathComponent(
                    String(format: "preflight-%02d.log", index + 1)
                )
                let timeout: Int
                if let deadline {
                    let remaining = Int(
                        ContinuousClock.now.duration(to: deadline).components.seconds
                    )
                    guard remaining > 15 else {
                        throw Go2ReplayHostPreflight.Failure.overallDeadlineExceeded
                    }
                    timeout = min(120, remaining - 15)
                } else {
                    timeout = 120
                }
                let status = try await Go2OwnedCommand.execute(
                    command: ["gst-inspect-1.0", element],
                    timeoutSeconds: timeout,
                    log: log
                )
                guard status == 0 else {
                    throw Go2ReplayHostPreflight.Failure.elementCheckFailed(
                        element,
                        status,
                        log.path
                    )
                }
            }
        }

        print("Go2 replay \(phase.rawValue) prerequisites verified")
    }

    private static func requirePrivateDirectory(_ url: URL) throws {
        var info = stat()
        guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFDIR,
            (info.st_mode & 0o077) == 0
        else {
            throw Go2ReplayHostPreflight.Failure.refused(
                "replay output must be an existing private directory"
            )
        }
    }

    private static func isExecutable(_ name: String, in environment: [String: String]) -> Bool {
        let path = environment["PATH", default: ""].split(
            separator: ":",
            omittingEmptySubsequences: false
        )
        return path.contains { directory in
            let base =
                directory.isEmpty ? FileManager.default.currentDirectoryPath : String(directory)
            return access(URL(fileURLWithPath: base).appendingPathComponent(name).path, X_OK) == 0
        }
    }

    private static func pathExistsWithoutFollowingLinks(_ path: String) throws -> Bool {
        var info = stat()
        if lstat(path, &info) == 0 { return true }
        guard errno == ENOENT else {
            throw Go2ReplayHostPreflight.Failure.systemCall("inspect \(path)", errno)
        }
        return false
    }

    private static func isCharacterDevice(_ path: String) throws -> Bool {
        var info = stat()
        guard lstat(path, &info) == 0 else {
            if errno == ENOENT { return false }
            throw Go2ReplayHostPreflight.Failure.systemCall("inspect \(path)", errno)
        }
        return (info.st_mode & S_IFMT) == S_IFCHR
    }
}

struct Go2ReplayHostPreflight {
    enum Phase: String, ExpressibleByArgument {
        case host
        case media
    }

    enum Failure: Error, LocalizedError {
        case refused(String)
        case elementCheckFailed(String, Int32, String)
        case systemCall(String, Int32)
        case overallDeadlineExceeded

        var errorDescription: String? {
            switch self {
            case .refused(let message): message
            case .elementCheckFailed(let element, let status, let log):
                "gst-inspect-1.0 failed for \(element) (\(status)); see \(log)"
            case .systemCall(let operation, let code): "\(operation) failed: errno \(code)"
            case .overallDeadlineExceeded: "media preflight exceeded its overall deadline"
            }
        }
    }

    static let requiredTools = [
        "sudo", "go", "python3", "unshare", "containerd", "ctr", "runc", "busybox", "ldd",
        "gst-launch-1.0", "gst-inspect-1.0",
    ]
    static let requiredElements = ["h264parse", "avdec_h264", "videoconvert", "fdsrc", "fdsink"]

    static func validateTools(_ availableTools: Set<String>) throws {
        if let missing = requiredTools.first(where: { !availableTools.contains($0) }) {
            throw Failure.refused("missing prerequisite: \(missing)")
        }
    }

    static func validateMedia(
        videoNodePresent: Bool,
        loopbackControlIsCharacterDevice: Bool,
        loopbackVersion: String
    ) throws {
        try validateCameraNode(videoNodePresent, message: "reserved video128 is already occupied")
        guard loopbackControlIsCharacterDevice else {
            throw Failure.refused("loopback control is not an existing character device")
        }
        guard loopbackVersion == "0.15.4" else {
            throw Failure.refused(
                "already installed loopback0.15.4 is required; no module change is authorized"
            )
        }
    }

    static func validateCameraNode(_ videoNodePresent: Bool, message: String) throws {
        guard !videoNodePresent else {
            throw Failure.refused(message)
        }
    }

    static func validateHost(platform: String, effectiveUID: Int) throws {
        guard platform == "linux" else {
            throw Failure.refused("Go2 replay requires the disposable Linux media host")
        }
        guard effectiveUID != 0 else {
            throw Failure.refused(
                "run coordinator as the ordinary VM user; only private kernel execution uses sudo"
            )
        }
    }

}
