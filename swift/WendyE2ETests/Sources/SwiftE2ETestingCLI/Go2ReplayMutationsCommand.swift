import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

struct MediaSourceMutationsCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "media-source-mutations",
        abstract: "Prepare exact media source mutation overlays.",
        shouldDisplay: false
    )

    @Option(name: .long, help: "Reviewed WendyOS checkout root.")
    var repository: String

    @Option(name: .long, help: "Existing private output directory for this replay.")
    var output: String

    @Option(name: .long, help: "Mutation set to prepare: go2, lite-camera or v4l2-ledger.")
    var suite: String

    func run() throws {
        let receipts = try MediaSourceMutations.prepare(
            repository: URL(fileURLWithPath: repository, isDirectory: true),
            output: URL(fileURLWithPath: output, isDirectory: true),
            suite: suite
        )
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        var data = try encoder.encode(receipts)
        data.append(0x0a)
        FileHandle.standardOutput.write(data)
    }
}

struct MediaSourceMutationReceipt: Codable, Equatable {
    let name: String
    let expectedError: String
    let sourcePaths: [String]

    private enum CodingKeys: String, CodingKey {
        case name
        case expectedError = "expected_error"
        case sourcePaths = "source_paths"
    }
}

struct MediaSourceMutations {
    private struct Replacement {
        let path: String
        let before: String
        let after: String
    }

    private struct Case {
        let suite: String
        let name: String
        let primary: Replacement
        let secondary: Replacement?
        let expectedError: String

        var replacements: [Replacement] { [primary] + [secondary].compactMap { $0 } }
    }

    private static let cases = [
        Case(
            suite: "go2",
            name: "old-cdr",
            primary: Replacement(
                path: "go/internal/agent/ros2camera/frame.go",
                before: "return decodeGo2Frame(payload)",
                after:
                    "data, width, height, err := decodeGo2FrontVideo(payload)\n\t\treturn Frame{Data: data, Width: width, Height: height, Codec: CodecMJPEG}, err"
            ),
            secondary: nil,
            expectedError: "Go2 resolution H264 decode failed:"
        ),
        Case(
            suite: "go2",
            name: "wrong-format",
            primary: Replacement(
                path: "go/internal/agent/ros2camera/writer_linux.go",
                before: "return v4l2PixFmtH264, nil",
                after: "return v4l2PixFmtMJPEG, nil"
            ),
            secondary: nil,
            expectedError: "Go2 writer kernel format is not H264 640x360"
        ),
        Case(
            suite: "go2",
            name: "empty-camera-label",
            primary: Replacement(
                path: "go/internal/shared/appconfig/annotation.go",
                before: "value = \"enabled=true\"",
                after: "value = \"\""
            ),
            secondary: Replacement(
                path: "go/internal/agent/containerd/helpers.go",
                before: "v = \"present=true\"",
                after: "v = \"\""
            ),
            expectedError: "Go2 camera entitlement did not retain active consumer"
        ),
        Case(
            suite: "lite-camera",
            name: "combined-setup-budget",
            primary: Replacement(
                path: "go/internal/agent/mcusource/supervisor.go",
                before:
                    "if connector, ok := tr.(interface{ Connect(context.Context) error }); ok {",
                after:
                    "if connector, ok := tr.(interface{ Connect(context.Context) error }); false && ok {"
            ),
            secondary: nil,
            expectedError: "Lite stream ended before kernel camera became live:"
        ),
        Case(
            suite: "lite-camera",
            name: "no-kernel-pixels",
            primary: Replacement(
                path: "go/internal/agent/ros2camera/writer_linux.go",
                before: "\tdata := frame.Data\n",
                after: "\tdata := []byte(nil)\n"
            ),
            secondary: nil,
            expectedError: "V4L2 consumer did not decode ten frames:"
        ),
        Case(
            suite: "v4l2-ledger",
            name: "receipt-time",
            primary: Replacement(
                path: "go/internal/agent/services/camera_share_pump.go",
                before: "return stampWithSampleID(f.sampleID)",
                after: "return stampWithSampleID(uint64(f.receiptBootNanos / 1000))"
            ),
            secondary: nil,
            expectedError: "V4L2 sample identity does not resolve in recorded camera index:"
        ),
    ]

    enum Failure: Error, LocalizedError {
        case invalid(String)
        case systemCall(String, Int32)

        var errorDescription: String? {
            switch self {
            case .invalid(let message): message
            case .systemCall(let operation, let code):
                "\(operation) failed: errno \(code)"
            }
        }
    }

    static func prepare(
        repository: URL,
        output: URL,
        suite: String = "go2"
    ) throws
        -> [MediaSourceMutationReceipt]
    {
        guard ["go2", "lite-camera", "v4l2-ledger"].contains(suite) else {
            throw Failure.invalid("unsupported media mutation set: \(suite)")
        }
        let root = repository.standardizedFileURL.resolvingSymlinksInPath()
        let destination = output.standardizedFileURL
        try requireDirectory(root, privateOutput: false)
        try requireDirectory(destination, privateOutput: true)
        guard destination.resolvingSymlinksInPath() == destination,
            root != destination, !isDescendant(destination, of: root)
        else {
            throw Failure.invalid("mutation output must be outside the reviewed checkout")
        }

        return try cases.filter { $0.suite == suite }.map { item in
            var overlay: [String: String] = [:]
            for replacement in item.replacements {
                let source = root.appendingPathComponent(replacement.path)
                    .standardizedFileURL
                let resolved = source.resolvingSymlinksInPath()
                guard source == resolved, isDescendant(source, of: root) else {
                    throw Failure.invalid(
                        "mutation source escapes or links outside checkout: \(replacement.path)"
                    )
                }
                var info = stat()
                guard lstat(source.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFREG else {
                    throw Failure.invalid(
                        "mutation source is not a regular file: \(replacement.path)"
                    )
                }
                let original = try String(contentsOf: source, encoding: .utf8)
                guard occurrences(of: replacement.before, in: original) == 1 else {
                    throw Failure.invalid("mutation site changed: \(replacement.path)")
                }

                let filename =
                    replacement.path == item.primary.path
                    ? "\(item.name).go"
                    : "\(item.name)-helpers.go"
                let staged = destination.appendingPathComponent(filename)
                try writeExclusive(
                    Data(
                        original.replacingOccurrences(
                            of: replacement.before,
                            with: replacement.after
                        ).utf8
                    ),
                    to: staged
                )
                overlay[source.path] = staged.path
            }

            let overlayURL = destination.appendingPathComponent("\(item.name).json")
            let overlayData =
                try JSONSerialization.data(
                    withJSONObject: ["Replace": overlay],
                    options: [.sortedKeys]
                ) + Data([0x0a])
            try writeExclusive(overlayData, to: overlayURL)
            return MediaSourceMutationReceipt(
                name: item.name,
                expectedError: item.expectedError,
                sourcePaths: item.replacements.map(\.path)
            )
        }
    }

    private static func requireDirectory(_ url: URL, privateOutput: Bool) throws {
        var info = stat()
        guard lstat(url.path, &info) == 0, (info.st_mode & S_IFMT) == S_IFDIR,
            !privateOutput || (info.st_mode & 0o077) == 0
        else {
            throw Failure.invalid(
                privateOutput
                    ? "output must be an existing private real directory"
                    : "repository must be a real directory"
            )
        }
    }

    private static func isDescendant(_ child: URL, of parent: URL) -> Bool {
        child.path.hasPrefix(parent.path.hasSuffix("/") ? parent.path : parent.path + "/")
    }

    private static func occurrences(of needle: String, in text: String) -> Int {
        guard !needle.isEmpty else { return 0 }
        return text.components(separatedBy: needle).count - 1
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
