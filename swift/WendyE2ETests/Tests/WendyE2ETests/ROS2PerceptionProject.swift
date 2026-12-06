import Foundation
import WendyE2ETesting
import WendyE2EWorkspace

#if os(macOS)
    import Darwin
#elseif os(Linux)
    import Glibc
#endif

enum ROS2PerceptionProject {
    static var sourceDirectory: URL {
        let repo = WendyE2EEnvironment.cliRepoDirectory.map { URL(fileURLWithPath: $0) }
            ?? CLIAndAgentScenario.repositoryRootDirectoryURL()
        return repo.appendingPathComponent("swift/Scripts/ROS2Perception")
    }

    static func prepare(_ cli: WendyE2ESession, app: String, recordingBag: Bool) async throws {
        guard let work = cli.workingDirectory else { throw CocoaError(.fileNoSuchFile) }
        let source = sourceDirectory
        let project = URL(fileURLWithPath: work).appendingPathComponent(app)
        let owner = try await loopback(cli, arguments: ["admit"], timeout: 90)
        try configure(project, source: source, owner: owner)
        if recordingBag {
            let bags = try await listBags(cli)
            try saveInitialBags(bags, in: project)
        }
    }

    static func listBags(_ cli: WendyE2ESession) async throws -> Data {
        let result = try await cli.run(
            executable: "/usr/bin/env",
            arguments: ["wendy", "--device", "127.0.0.1:50051", "device", "ros2", "bag", "list", "--json"],
            timeoutSeconds: 90, requireUTF8: true
        )
        try result.requireSuccess()
        return Data(result.stdout.utf8)
    }

    static func loopback(_ cli: WendyE2ESession, arguments: [String], timeout: Int) async throws -> Data {
        let tool = try URL(fileURLWithPath: WendyE2ESession.processRunnerPath())
            .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
        let result = try await cli.run(
            executable: tool.path, arguments: ["ros-loopback"] + arguments,
            timeoutSeconds: timeout, requireUTF8: true
        )
        try result.requireSuccess()
        return Data(result.stdout.utf8)
    }

    private static func configure(_ project: URL, source: URL, owner: Data) throws {
        let art = project.appendingPathComponent("perception")
        try createDirectory(art)
        try owner.write(to: art.appendingPathComponent("binding.json"), options: .withoutOverwriting)
        try createDirectory(art.appendingPathComponent("download"))

        let config = project.appendingPathComponent("wendy.json")
        var manifest = try WendyFixtureJSON.object(Data(contentsOf: config))
        guard var services = manifest["services"] as? [String: Any],
            services.removeValue(forKey: "listener") != nil
        else { throw CocoaError(.fileReadCorruptFile) }
        manifest["services"] = services
        try JSONSerialization.data(withJSONObject: manifest, options: [.sortedKeys]).write(to: config)
        let talker = project.appendingPathComponent("talker")
        for file in [
            "image_source.py", "peer.py", "build.stagefile.yaml", "build.stagefile.lock.yaml",
        ] {
            try Data(contentsOf: source.appendingPathComponent(file)).write(to: talker.appendingPathComponent(file))
        }
        try Data(("p" + project.lastPathComponent.suffix(12)).utf8).write(to: talker.appendingPathComponent("identity"))
    }

    private static func createDirectory(_ directory: URL) throws {
        #if os(macOS) || os(Linux)
            guard mkdir(directory.path, 0o700) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    static func bagRows(_ bytes: Data) throws -> [[String: Any]] {
        guard FixtureJSONSyntax.problem(in: bytes) == nil,
            let rows = try JSONSerialization.jsonObject(with: bytes) as? [[String: Any]],
            rows.allSatisfy({ $0["name"] != nil })
        else { throw CocoaError(.fileReadCorruptFile) }
        return rows
    }

    private static func saveInitialBags(_ bytes: Data, in project: URL) throws {
        let rows = try bagRows(bytes)
        guard !rows.contains(where: { $0["name"] as? String == project.lastPathComponent }) else {
            throw CocoaError(.fileWriteFileExists, userInfo: [NSLocalizedDescriptionKey: "Bag already exists: " + project.lastPathComponent])
        }
        try bytes.write(to: project.appendingPathComponent("perception/initial-bags.json"), options: .withoutOverwriting)
    }
}
