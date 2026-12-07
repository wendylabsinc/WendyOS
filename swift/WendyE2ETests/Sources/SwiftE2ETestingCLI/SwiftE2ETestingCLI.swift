import ArgumentParser
import Foundation
import WendyE2ETesting

@main
struct SwiftE2ETestingCLI: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "swift-e2e-testing",
        abstract: "Utilities for Swift E2E behavioral specs.",
        subcommands: [
            ReferenceCommand.self,
            HostSensorLoopbackCommand.self,
            ROS2InteropCommand.self,
            Go2BridgeDeadlinesCommand.self,
            Go2RecordedArchiveCommand.self,
            Go2CameraPlanCommand.self,
            Go2ReplayAdmissionCommand.self,
            Go2ReplayBuildCommand.self,
            Go2ReplayPreflightCommand.self,
            Go2ReplayCaseCommand.self,
            Go2RecordedReplayRunCommand.self,
            Go2RecordedReplaySupervisorCommand.self,
            Go2ReplayRecoveryCommand.self,
            MediaSourceMutationsCommand.self,
            V4L2ModuleProvenanceCommand.self,
            Go2ReplayResultCommand.self,
            Go2OwnedCommand.self,
            Go2CameraCleanupCommand.self,
            LiteCameraCleanupCommand.self,
            SourceRestartLoopbackCommand.self,
            SensorLinkAudioPreparationCommand.self,
            HostedAudioModulesCommand.self,
            SensorLinkAudioRunCommand.self,
            SensorLinkAudioFixtureCommand.self,
            PacketBackendCommand.self,
            ROSDiscoveryPolicyCommand.self,
            ROSScopePreparationCommand.self,
            DeviceCacheCommand.self, LimitedAuthCommand.self, ManagedPortCommand.self,
            BuildFailureLogCommand.self, HTTPAppTCPProbe.self, HTTPAppAddressCommand.self,
            FirstAppSnapshotCommand.self, FirstAppAuthoringCommand.self, ManagedAgentCommand.self,
            CameraDHCPFixtureCommand.self, V4L2FeedCommand.self, ROS2LoopbackCommand.self,
            DevEnrollmentReceiptCommand.self,
            CaptureCommand.self, SourceCommand.self,
            SuiteWatchdogCommand.self,
            ContextFixtureCommand.self,
            ConnectionObservationCommand.self,
            AggregateCommand.self,
            ReportCommand.self,
            ResourceFilesCommand.self,
            ResourceFixtureCommand.self,
            ReviewCommand.self,
        ]
    )

    static func main() async {
        if CameraDHCPCallback.isRequested(environment: ProcessInfo.processInfo.environment) {
            do {
                try await CameraDHCPFixtureCommand.runCallback(
                    arguments: Array(CommandLine.arguments.dropFirst())
                )
            } catch {
                exit(withError: error)
            }
            return
        }

        await main(nil)
    }
}

struct ReferenceCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "reference",
        abstract: "Generate reference documentation from Swift E2E tests.",
        discussion: """
            Each path may be a Swift test file or a directory containing Swift test files.
            Without --output, generated documentation is written to stdout. With --output,
            one document is written per Swift test file, along with an index.
            """
    )

    @Flag(help: "Include source file and line metadata.")
    var includeSourceLocations = false

    @Flag(help: "Include static enabled/disabled/conditional availability and trait source.")
    var includeDisabledState = false

    @Flag(help: "Include source locations and static availability metadata.")
    var specReview = false

    @Option(name: .long, help: "Output format: markdown, md, html, or json.")
    var format: ReferenceFormat = .markdown

    @Option(name: [.short, .long], help: "Write generated files and index to this directory.")
    var output: String?

    @Argument(help: "Swift test files or directories containing Swift test files.")
    var paths: [String] = []

    mutating func run() throws {
        guard !paths.isEmpty else {
            throw ValidationError("Missing path.")
        }

        let options = WendyE2EReference.RenderOptions(
            includeSourceLocations: includeSourceLocations || specReview,
            includeDisabledState: includeDisabledState || specReview
        )
        try validateFormatOption()
        let sourceFiles = try paths.flatMap(referenceSourceFiles)

        if let output {
            let fileCount = try writeReferenceFiles(
                sourceFiles: sourceFiles,
                outputDirectory: output,
                format: format,
                options: options
            )
            print("Wrote \(fileCount) \(format.description) reference file(s) to \(output)")
            return
        }

        var documents: [WendyE2EReference.Document] = []
        for sourceFile in sourceFiles {
            let parsed = try WendyE2EReference.parseFile(at: sourceFile)
            documents.append(
                contentsOf: parsed
            )
        }
        print(try format.render(documents, options: options), terminator: "")
    }

    private func validateFormatOption() throws {
        let count = CommandLine.arguments.filter { argument in
            argument == "--format" || argument.hasPrefix("--format=")
        }.count
        guard count <= 1 else {
            throw ValidationError("Specify --format only once.")
        }
    }
}

enum ReferenceFormat: String, ExpressibleByArgument, CustomStringConvertible {
    case markdown
    case html
    case json

    init?(argument: String) {
        switch argument.lowercased() {
        case "markdown", "md":
            self = .markdown
        case "html":
            self = .html
        case "json":
            self = .json
        default:
            return nil
        }
    }

    var description: String {
        switch self {
        case .markdown:
            "Markdown"
        case .html:
            "HTML"
        case .json:
            "JSON"
        }
    }

    var indexFileName: String {
        switch self {
        case .markdown:
            "index.md"
        case .html:
            "index.html"
        case .json:
            "index.json"
        }
    }

    func fileName(forTitle title: String) -> String {
        switch self {
        case .markdown:
            WendyE2EReference.markdownFileName(forTitle: title)
        case .html:
            WendyE2EReference.htmlFileName(forTitle: title)
        case .json:
            WendyE2EReference.jsonFileName(forTitle: title)
        }
    }

    func render(
        _ documents: [WendyE2EReference.Document],
        options: WendyE2EReference.RenderOptions
    ) throws -> String {
        switch self {
        case .markdown:
            WendyE2EReference.renderMarkdown(documents, options: options)
        case .html:
            WendyE2EReference.renderHTML(documents, options: options)
        case .json:
            try WendyE2EReference.renderJSON(documents, options: options)
        }
    }

    func renderIndex(_ entries: [WendyE2EReference.IndexEntry], title: String) throws -> String {
        switch self {
        case .markdown:
            WendyE2EReference.renderMarkdownIndex(entries, title: title)
        case .html:
            WendyE2EReference.renderHTMLIndex(entries, title: title)
        case .json:
            try WendyE2EReference.renderJSONIndex(entries, title: title)
        }
    }
}

private func writeReferenceFiles(
    sourceFiles: [String],
    outputDirectory: String,
    format: ReferenceFormat,
    options: WendyE2EReference.RenderOptions
) throws -> Int {
    // Validate every source before creating output; malformed input must not
    // leave a successful-looking partial reference directory.
    let sourceDocuments = try sourceFiles.map { sourceFile in
        let parsed = try WendyE2EReference.parseFile(at: sourceFile)
        return parsed
    }
    let outputURL = URL(fileURLWithPath: outputDirectory)
    try FileManager.default.createDirectory(
        at: outputURL,
        withIntermediateDirectories: true
    )

    var fileCount = 0
    var indexEntries: [WendyE2EReference.IndexEntry] = []
    for documents in sourceDocuments {
        guard let topLevelDocument = documents.first else {
            continue
        }

        let fileName = format.fileName(forTitle: topLevelDocument.title)
        let rendered = try format.render(documents, options: options)
        try rendered.write(
            to: outputURL.appendingPathComponent(fileName),
            atomically: true,
            encoding: .utf8
        )
        fileCount += 1
        for (documentIndex, document) in documents.enumerated() {
            indexEntries.append(
                WendyE2EReference.IndexEntry(
                    title: document.title,
                    fileName: fileName,
                    anchor: documentIndex == 0
                        ? nil : WendyE2EReference.markdownAnchor(forTitle: document.title)
                )
            )
        }
    }

    let index = try format.renderIndex(indexEntries, title: "Wendy E2E Reference")
    try index.write(
        to: outputURL.appendingPathComponent(format.indexFileName),
        atomically: true,
        encoding: .utf8
    )

    return fileCount
}

private func referenceSourceFiles(for path: String) throws -> [String] {
    var isDirectory: ObjCBool = false
    guard FileManager.default.fileExists(atPath: path, isDirectory: &isDirectory) else {
        throw ValidationError("Path not found: \(path)")
    }

    if !isDirectory.boolValue {
        return [path]
    }

    guard let enumerator = FileManager.default.enumerator(atPath: path) else {
        throw ValidationError("Directory cannot be read: \(path)")
    }

    return enumerator.compactMap { element -> String? in
        guard let relativePath = element as? String, relativePath.hasSuffix(".swift") else {
            return nil
        }
        return URL(fileURLWithPath: path).appendingPathComponent(relativePath).path
    }.sorted()
}
