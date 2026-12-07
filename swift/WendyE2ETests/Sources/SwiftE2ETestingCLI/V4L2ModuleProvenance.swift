import ArgumentParser
import Crypto
import Foundation

struct V4L2ModuleProvenanceCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "v4l2-module-provenance",
        abstract: "Verify the pinned V4L2 module source and Builder recipe."
    )

    @Argument(help: "Paths required by the selected operation.")
    var arguments: [String]

    @Option(
        help: "Operation: validate, record-build, record-module, apply-patches or verify-patched."
    )
    var mode: Mode = .validate

    mutating func run() throws {
        try V4L2ModuleProvenance.run(mode: mode, arguments: arguments)
    }

    enum Mode: String, ExpressibleByArgument {
        case validate
        case recordBuild = "record-build"
        case recordModule = "record-module"
        case applyPatches = "apply-patches"
        case verifyPatched = "verify-patched"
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

    static func run(mode: V4L2ModuleProvenanceCommand.Mode, arguments: [String]) throws {
        switch mode {
        case .validate:
            guard arguments.count == 3 else {
                throw Failure("validate requires source, Builder, and output paths")
            }
            let report = try validate(
                source: URL(fileURLWithPath: arguments[0]),
                builder: URL(fileURLWithPath: arguments[1])
            )
            try writeJSON(report, to: URL(fileURLWithPath: arguments[2]))
        case .recordBuild:
            guard arguments.count == 3 else {
                throw Failure("record-build requires output, repository, and test binary paths")
            }
            try recordBuild(
                output: URL(fileURLWithPath: arguments[0]),
                repository: URL(fileURLWithPath: arguments[1]),
                binary: URL(fileURLWithPath: arguments[2])
            )
        case .recordModule:
            guard arguments.count == 2 else {
                throw Failure("record-module requires module and output paths")
            }
            try recordModule(
                module: URL(fileURLWithPath: arguments[0]),
                output: URL(fileURLWithPath: arguments[1])
            )
        case .applyPatches:
            guard arguments.count == 2 else {
                throw Failure("apply-patches requires source and provenance paths")
            }
            try applyPatches(
                source: URL(fileURLWithPath: arguments[0]),
                provenance: URL(fileURLWithPath: arguments[1])
            )
        case .verifyPatched:
            guard arguments.count == 2 else {
                throw Failure("verify-patched requires source file and provenance paths")
            }
            try verifyPatched(
                source: URL(fileURLWithPath: arguments[0]),
                provenance: URL(fileURLWithPath: arguments[1])
            )
        }
    }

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

    static func recordBuild(output: URL, repository: URL, binary: URL) throws {
        let paths = [
            "go/internal/agent/services/ipcam_output_queue_linux_test.go",
            "go/internal/agent/services/v4l2_output_compatibility_linux_test.go",
            ".github/scripts/test-v4l2-output-queue-module.sh",
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/OwnedCommand.swift",
            "swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/V4L2ModuleProvenance.swift",
        ]
        var files: [String: String] = [:]
        for path in paths {
            files[path] = try sha256(repository.appending(path: path))
        }
        files[binary.path] = try sha256(binary)
        try writeJSON(
            ["wendyos_revision": try git(repository, ["rev-parse", "HEAD"]), "files": files],
            to: output
        )
    }

    static func recordModule(module: URL, output: URL) throws {
        let version = try command("modinfo", ["-F", "version", module.path])
        let vermagic = try command("modinfo", ["-F", "vermagic", module.path])
        let sourceVersion = try command("modinfo", ["-F", "srcversion", module.path])
        let kernelRelease = try command("uname", ["-r"])
        try writeJSON(
            try moduleReceipt(
                module: module,
                kernelRelease: kernelRelease,
                version: version,
                vermagic: vermagic,
                sourceVersion: sourceVersion
            ),
            to: output
        )
    }

    static func moduleReceipt(
        module: URL,
        kernelRelease: String,
        version: String,
        vermagic: String,
        sourceVersion: String
    ) throws -> [String: String] {
        guard version == "0.15.4",
            let moduleKernel = vermagic.split(whereSeparator: \.isWhitespace).first,
            moduleKernel == kernelRelease
        else {
            throw Failure("module version/kernel ABI mismatch")
        }
        return [
            "sha256": try sha256(module),
            "kernel_release": kernelRelease,
            "version": version,
            "vermagic": vermagic,
            "srcversion": sourceVersion,
        ]
    }

    static func applyPatches(source: URL, provenance: URL) throws {
        let report = try readJSON(provenance)
        guard let patches = report["patches"] as? [String], !patches.isEmpty else {
            throw Failure("provenance has no patch list")
        }
        for patch in patches {
            try runGit(source, ["apply", "--check", patch])
            try runGit(source, ["apply", patch])
        }
    }

    static func verifyPatched(source: URL, provenance: URL) throws {
        let report = try readJSON(provenance)
        guard let expected = report["patched_source_sha256"] as? String,
            try sha256(source) == expected
        else {
            throw Failure("patched source differs from reviewed Builder candidate")
        }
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

    private static func writeJSON(_ object: [String: Any], to output: URL) throws {
        let data = try JSONSerialization.data(
            withJSONObject: object,
            options: [.prettyPrinted, .sortedKeys]
        )
        var bytes = data
        bytes.append(0x0a)
        try bytes.write(to: output, options: .withoutOverwriting)
    }

    private static func readJSON(_ file: URL) throws -> [String: Any] {
        guard
            let object = try JSONSerialization.jsonObject(with: Data(contentsOf: file))
                as? [String: Any]
        else {
            throw Failure("invalid provenance JSON")
        }
        return object
    }

    private static func command(_ executable: String, _ arguments: [String]) throws -> String {
        try run(URL(fileURLWithPath: "/usr/bin/env"), [executable] + arguments, timeoutSeconds: 10)
    }

    private static func runGit(_ root: URL, _ arguments: [String]) throws {
        _ = try run(URL(fileURLWithPath: "/usr/bin/env"), ["git", "-C", root.path] + arguments)
    }

    private static func git(_ root: URL, _ arguments: [String]) throws -> String {
        try run(
            URL(fileURLWithPath: "/usr/bin/env"),
            ["git", "-C", root.path] + arguments,
            timeoutSeconds: 10
        )
    }

    private static func run(
        _ executable: URL,
        _ arguments: [String],
        timeoutSeconds: Int? = nil
    ) throws -> String {
        let process = Process()
        #if os(Linux)
            if let timeoutSeconds {
                process.executableURL = URL(fileURLWithPath: "/usr/bin/timeout")
                process.arguments =
                    ["--kill-after=1s", "\(timeoutSeconds)s", executable.path] + arguments
            } else {
                process.executableURL = executable
                process.arguments = arguments
            }
        #else
            process.executableURL = executable
            process.arguments = arguments
        #endif
        let output = Pipe()
        let error = Pipe()
        process.standardOutput = output
        process.standardError = error
        try process.run()
        let data = output.fileHandleForReading.readDataToEndOfFile()
        let errorData = error.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        guard process.terminationStatus == 0, let value = String(data: data, encoding: .utf8) else {
            let detail =
                String(data: errorData, encoding: .utf8)?.trimmingCharacters(
                    in: .whitespacesAndNewlines
                ) ?? ""
            throw Failure(
                "command failed: \(arguments.joined(separator: " "))\(detail.isEmpty ? "" : ": \(detail)")"
            )
        }
        return value.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    struct Failure: Error, LocalizedError {
        let message: String
        init(_ message: String) { self.message = message }
        var errorDescription: String? { message }
    }
}
