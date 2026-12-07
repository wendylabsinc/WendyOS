import ArgumentParser
import Foundation

struct Go2RecordedArchiveCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "go2-recording-archive",
        abstract: "Validate and stage an archived Go2 camera recording.",
        subcommands: [
            Go2RecordedArchiveValidate.self, Go2RecordedArchiveManifest.self,
            Go2RecordedArchivePrepare.self, Go2RecordedArchiveVerifyPrepared.self,
        ]
    )
}

struct Go2RecordedArchiveVerifyPrepared: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "verify-prepared",
        abstract: "Revalidate a prepared Go2 replay and its sealed manifest."
    )

    @Option(name: .long) var archive: String
    @Option(name: .long) var plan: String
    @Option(name: .long) var provenance: String
    @Option(name: .long) var manifest: String
    @Option(name: .long, help: "Exact robot serial confirmed by the operator.")
    var confirmRobotSerial: String
    @Option(name: .long, help: "Digest recorded at the first verification.")
    var expectedManifestSHA256: String?

    func run() throws {
        let result = try Go2RecordingArchiveContract.verifyPreparedReplay(
            archive: URL(fileURLWithPath: archive, isDirectory: true),
            plan: URL(fileURLWithPath: plan),
            provenance: URL(fileURLWithPath: provenance, isDirectory: true),
            replayManifest: URL(fileURLWithPath: manifest),
            confirmedSerial: confirmRobotSerial,
            expectedManifestSHA256: expectedManifestSHA256
        )
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        var data = try encoder.encode(
            Go2PreparedReplayEvidence(
                manifest: result.manifest,
                manifestSHA256: result.manifestSHA256
            )
        )
        data.append(0x0a)
        FileHandle.standardOutput.write(data)
    }
}

struct Go2PreparedReplayEvidence: Codable, Equatable {
    let manifest: Go2RecordingArchiveContract.Manifest
    let manifestSHA256: String

    private enum CodingKeys: String, CodingKey {
        case manifest
        case manifestSHA256 = "replay_manifest_sha256"
    }
}

struct Go2RecordedArchiveManifest: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "manifest",
        abstract: "Read a duplicate-key-free prepared replay manifest."
    )

    @Option(name: .long) var path: String

    func run() throws {
        let manifest = try Go2RecordingArchiveContract.readManifest(URL(fileURLWithPath: path))
        try writeManifestJSON(manifest)
    }
}

struct Go2RecordedArchiveValidate: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "validate",
        abstract: "Validate archived recording bytes without claiming physical acceptance."
    )

    @Option(name: .long) var archive: String
    @Option(name: .long) var plan: String
    @Option(name: .long) var provenance: String
    @Option(name: .long, help: "Exact robot serial confirmed by the operator.")
    var confirmRobotSerial: String

    func run() throws {
        let manifest = try Go2RecordingArchiveContract.validate(
            archive: URL(fileURLWithPath: archive, isDirectory: true),
            plan: URL(fileURLWithPath: plan),
            provenance: URL(fileURLWithPath: provenance, isDirectory: true),
            confirmedSerial: confirmRobotSerial
        )
        try writeManifestJSON(manifest)
    }
}

private func writeManifestJSON(_ manifest: Go2RecordingArchiveContract.Manifest) throws {
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
    var data = try encoder.encode(manifest)
    data.append(0x0a)
    FileHandle.standardOutput.write(data)
}

struct Go2RecordedArchivePrepare: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "prepare",
        abstract: "Copy and revalidate a sealed Go2 recording into a new private directory."
    )

    @Option(name: .long) var archive: String
    @Option(name: .long) var plan: String
    @Option(name: .long) var provenance: String
    @Option(name: .long) var output: String
    @Option(name: .long, help: "Exact robot serial confirmed by the operator.")
    var confirmRobotSerial: String

    func run() throws {
        let target = URL(fileURLWithPath: output, isDirectory: true).standardizedFileURL
        _ = try Self.prepare(
            archive: URL(fileURLWithPath: archive, isDirectory: true),
            plan: URL(fileURLWithPath: plan),
            provenance: URL(fileURLWithPath: provenance, isDirectory: true),
            output: target,
            confirmedSerial: confirmRobotSerial
        )
        print("Prepared exact archived bytes; physical acceptance remains not_run: \(target.path)")
    }

    static func prepare(
        archive sourceArchive: URL,
        plan sourcePlan: URL,
        provenance sourceProvenance: URL,
        output target: URL,
        confirmedSerial: String
    ) throws -> Go2RecordingArchiveContract.Manifest {
        let manifest = try Go2RecordingArchiveContract.validate(
            archive: sourceArchive,
            plan: sourcePlan,
            provenance: sourceProvenance,
            confirmedSerial: confirmedSerial
        )
        try Go2RecordingArchiveContract.createNewOutputDirectory(target)

        let files = FileManager.default
        let corpus = target.appendingPathComponent("corpus", isDirectory: true)
        let copiedProvenance = target.appendingPathComponent("provenance", isDirectory: true)
        try files.createDirectory(at: corpus, withIntermediateDirectories: false)
        try files.createDirectory(at: copiedProvenance, withIntermediateDirectories: false)
        try files.copyItem(at: sourcePlan, to: target.appendingPathComponent("plan.json"))
        for sample in ["recording.json"] + manifest.samples.map(\.file) {
            try files.copyItem(
                at: sourceArchive.appendingPathComponent(sample),
                to: corpus.appendingPathComponent(sample)
            )
        }
        for name in manifest.provenanceSHA256.keys.sorted() {
            try files.copyItem(
                at: sourceProvenance.appendingPathComponent(name),
                to: copiedProvenance.appendingPathComponent(name)
            )
        }

        let copiedManifest = try Go2RecordingArchiveContract.validate(
            archive: corpus,
            plan: target.appendingPathComponent("plan.json"),
            provenance: copiedProvenance,
            confirmedSerial: confirmedSerial
        )
        guard copiedManifest == manifest else {
            throw Go2RecordingArchiveContract.Failure.invalid("archive changed during preparation")
        }
        try Go2RecordingArchiveContract.writeManifest(
            manifest,
            to: target.appendingPathComponent("replay.json")
        )
        return manifest
    }
}
