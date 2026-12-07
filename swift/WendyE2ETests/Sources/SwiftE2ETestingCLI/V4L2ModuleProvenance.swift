import ArgumentParser
import Crypto
import Foundation

struct V4L2ModuleProvenanceCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "v4l2-module-provenance",
        abstract: "Verify the pinned V4L2 module source and Builder recipe."
    )

    @Argument(help: "Exact upstream v4l2loopback checkout.")
    var source: String

    @Argument(help: "Exact WendyOS Builder checkout.")
    var builder: String

    @Argument(help: "New provenance JSON output path.")
    var output: String

    mutating func run() throws {
        let report = try V4L2ModuleProvenance.validate(
            source: URL(fileURLWithPath: source),
            builder: URL(fileURLWithPath: builder)
        )
        let data = try JSONSerialization.data(
            withJSONObject: report,
            options: [.prettyPrinted, .sortedKeys]
        )
        try (data + Data([0x0a])).write(
            to: URL(fileURLWithPath: output),
            options: .withoutOverwriting
        )
    }
}

enum V4L2ModuleProvenance {
    struct Pins: Equatable {
        let upstreamRevision: String
        let builderRevision: String
        let sourceSHA256: String
        let patchedSourceSHA256: String
        let recipeSHA256: String
        let freshPatchSHA256: String
        let patchSHA256: String

        static let current = Pins(
            upstreamRevision: "0f9ee86760b7f2bea174b7e3e7a1d38845da0ab4",
            builderRevision: "21bf838798dc16ac2bdbf3e7d1c0e0d88c74fd65",
            sourceSHA256: "a3e78c9ee061e5ce81b0ea45bb1730ce531b5ece7194f56a47d831ec2d009c2b",
            patchedSourceSHA256: "35942b3c7461a11c69bdf22b1748ade248ad80b76ac7857ff75da697552576a9",
            recipeSHA256: "b70285d1b139f1cfa69f3aad0733467c1be373cf88de7abf2583caa3cba57135",
            freshPatchSHA256: "504b7cce2c2952b32091a56bdbc8ee33472cd8d24f85374a4a88e98ab84e7601",
            patchSHA256: "b27ee9278d8b296e6add0880eea5eea007e8baa0f96d90b46a7f5672c5ed6121"
        )
    }

    static let recipeRelativePath = "recipes-kernel/v4l2loopback/v4l2loopback_0.15.4.bb"
    static let patchRelativePaths = [
        "recipes-kernel/v4l2loopback/files/0001-output-completion-queue.patch",
        "recipes-kernel/v4l2loopback/files/0002-fresh-capture-start.patch",
    ]

    static func validate(source: URL, builder: URL, pins: Pins = .current) throws -> [String: Any] {
        let source = source.standardizedFileURL.resolvingSymlinksInPath()
        let builder = builder.standardizedFileURL.resolvingSymlinksInPath()
        guard try git(source, ["rev-parse", "HEAD"]) == pins.upstreamRevision else {
            throw Failure("unexpected upstream revision")
        }
        guard try git(builder, ["rev-parse", "HEAD"]) == pins.builderRevision else {
            throw Failure("unexpected Builder revision")
        }
        let upstreamChanges = try git(source, ["diff", "--name-status", "HEAD", "--"])
        guard upstreamChanges.isEmpty || upstreamChanges == "D\t.gitversion" else {
            throw Failure("upstream has changes beyond the release version marker")
        }
        guard try git(builder, ["diff", "--name-status", "HEAD", "--"]).isEmpty else {
            throw Failure("Builder checkout differs from the pinned commit")
        }

        let recipeURL = builder.appending(path: recipeRelativePath)
        let patchURLs = patchRelativePaths.map { builder.appending(path: $0) }
        let actual: [String: String] = [
            "source_sha256": try sha256(source.appending(path: "v4l2loopback.c")),
            "recipe_sha256": try sha256(recipeURL),
            "patch_sha256": try sha256(patchURLs[0]),
            "fresh_patch_sha256": try sha256(patchURLs[1]),
        ]
        let expected = [
            "source_sha256": pins.sourceSHA256,
            "recipe_sha256": pins.recipeSHA256,
            "patch_sha256": pins.patchSHA256,
            "fresh_patch_sha256": pins.freshPatchSHA256,
        ]
        for key in expected.keys.sorted() where actual[key] != expected[key] {
            throw Failure("unexpected \(key)")
        }

        let recipe = try String(contentsOf: recipeURL, encoding: .utf8)
        let revisionLine = "SRCREV = \"\(pins.upstreamRevision)\""
        guard recipe.components(separatedBy: revisionLine).count - 1 == 1 else {
            throw Failure("recipe does not select the verified upstream source")
        }
        let selectedPatches = try recipePatchNames(recipe)
        let expectedPatches = patchURLs.map(\.lastPathComponent)
        guard selectedPatches == expectedPatches else {
            throw Failure("recipe does not apply the exact candidate patches in order")
        }

        return [
            "upstream_revision": pins.upstreamRevision,
            "builder_revision": pins.builderRevision,
            "source_sha256": pins.sourceSHA256,
            "patched_source_sha256": pins.patchedSourceSHA256,
            "recipe_sha256": pins.recipeSHA256,
            "fresh_patch_sha256": pins.freshPatchSHA256,
            "patch_sha256": pins.patchSHA256,
            "source": source.path,
            "builder": builder.path,
            "patches": patchURLs.map(\.path),
        ]
    }

    private static func recipePatchNames(_ recipe: String) throws -> [String] {
        let pattern = #"file://([\w.-]+\.patch)"#
        let expression = try NSRegularExpression(pattern: pattern)
        let range = NSRange(recipe.startIndex..., in: recipe)
        return expression.matches(in: recipe, range: range).compactMap { match in
            guard let capture = Range(match.range(at: 1), in: recipe) else { return nil }
            return String(recipe[capture])
        }
    }

    private static func sha256(_ file: URL) throws -> String {
        let values = try file.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
        guard values.isRegularFile == true, values.isSymbolicLink != true else {
            throw Failure("expected regular owned source file: \(file.path)")
        }
        return SHA256.hash(data: try Data(contentsOf: file)).map { String(format: "%02x", $0) }
            .joined()
    }

    private static func git(_ root: URL, _ arguments: [String]) throws -> String {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/env")
        process.arguments = ["git", "-C", root.path] + arguments
        let output = Pipe()
        process.standardOutput = output
        process.standardError = Pipe()
        try process.run()
        let data = output.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        guard process.terminationStatus == 0, let value = String(data: data, encoding: .utf8) else {
            throw Failure("git command failed: \(arguments.joined(separator: " "))")
        }
        return value.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    struct Failure: Error, LocalizedError {
        let message: String
        init(_ message: String) { self.message = message }
        var errorDescription: String? { message }
    }
}
