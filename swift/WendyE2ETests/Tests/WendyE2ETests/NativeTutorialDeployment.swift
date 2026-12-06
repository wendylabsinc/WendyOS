import Foundation
import Testing
import WendyE2ETesting
import WendyE2EWorkspace

struct NativeTutorialDeployment {
    enum Phase { case initial, source, recipe }
    struct Snapshot {
        let deviceManifest, payload: String
        let runtimeConfig: Data
        let layout: NativeTutorialImage.Layout?
    }
    let cli: WendyE2ESession
    let app: String
    let example: URL

    private struct ProcessIdentity {
        let directory: URL
        let birth: String

        init(_ value: String) throws {
            let pair = value.split(whereSeparator: \.isWhitespace)
            guard pair.count == 2,
                pair.allSatisfy({ !$0.isEmpty && $0.utf8.allSatisfy { (48...57).contains($0) } }),
                let pid = Int32(pair[0]), pid > 0
            else { throw AppTerminalError("Expected tutorial task PID and birth") }
            directory = URL(fileURLWithPath: "/proc/" + String(pid))
            birth = String(pair[1])
            try verify()
        }

        func verify() throws {
            let info = try String(
                contentsOf: directory.appendingPathComponent("stat"),
                encoding: .utf8
            )
            guard let close = info.lastIndex(of: ")") else {
                throw AppTerminalError("Malformed task stat")
            }
            let fields = info[info.index(after: close)...].split(whereSeparator: \.isWhitespace)
            try NativeTutorialImage.require(
                fields.count > 19 && fields[19] == birth,
                "Tutorial process birth changed"
            )
        }

        func effectiveUID() throws -> Int {
            let status = try String(
                contentsOf: directory.appendingPathComponent("status"),
                encoding: .utf8
            )
            let rows = status.split(whereSeparator: \.isNewline).filter { $0.hasPrefix("Uid:") }
            let fields = rows.first?.split(whereSeparator: \.isWhitespace) ?? []
            guard rows.count == 1, fields.count == 5,
                fields.dropFirst().allSatisfy({ $0.utf8.allSatisfy { (48...57).contains($0) } }),
                let value = Int(fields[2])
            else { throw AppTerminalError("Missing task UID values") }
            return value
        }
    }

    private func record(_ object: [String: Any], at file: URL) async throws {
        let bytes = try JSONSerialization.data(
            withJSONObject: object,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
        try bytes.write(to: file, options: .withoutOverwriting)
        try await cli.sh("/bin/cat " + LocalCLIAssertions.quote(file.path)) { result in
            try result.requireSuccess()
            try NativeTutorialImage.require(
                result.stdout.utf8.elementsEqual(bytes),
                "Incomplete tutorial observation recording"
            )
        }
    }

    /// Shell stdout is text. Preserve the command's original bytes for the OCI decoder.
    static func contentBytes(
        _ cli: WendyE2ESession,
        command: [String],
        at file: URL
    ) async throws -> Data {
        let q = LocalCLIAssertions.quote
        try await cli.sh(
            "ulimit -f 32768 && " + command.map(q).joined(separator: " ") + " > " + q(file.path)
        ) {
            try $0.requireSuccess()
        }
        return try AppsFixtureFiles.withDirectory(cli, path: file.deletingLastPathComponent().path)
        {
            try $0.read(file.lastPathComponent, limit: 16 << 20)
        }
    }

    private func ctr(_ args: [String]) async throws -> String {
        #if os(Linux) || os(macOS)
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["ctr", "-n", "default"] + args,
                timeoutSeconds: 30,
                requireUTF8: true
            )
            guard result.status.isSuccess else {
                throw AppTerminalError("Read native tutorial inventory: \(result.status)")
            }
            return result.stdout
        #else
            throw AppsFixtureFiles.Failure.unsupportedSession
        #endif
    }

    private func row(_ kind: String, _ id: String) async throws -> [Substring] {
        let rows = try await ctr([kind, "ls"]).split(whereSeparator: \.isNewline)
            .map { $0.split(whereSeparator: \.isWhitespace) }.filter { $0.first == Substring(id) }
        guard rows.count == 1, let row = rows.first else {
            throw AppTerminalError("Expected one " + kind + " row for " + id)
        }
        return row
    }

    private static func mode(_ file: URL) throws -> Int {
        let info = try FileManager.default.attributesOfItem(atPath: file.path)
        guard info[.type] as? FileAttributeType == .typeRegular,
            let mode = info[.posixPermissions] as? NSNumber
        else {
            throw AppTerminalError("Expected regular tutorial source")
        }
        return mode.intValue
    }

    private func expectInput(_ work: URL, phase: Phase) throws -> (URL, Data) {
        let url = work.appendingPathComponent(app)
        let file = url.appendingPathComponent("app.py")
        let original = try Data(contentsOf: example.appendingPathComponent("app.py"))
        var expected = original
        if phase != .initial {
            let marker = Data("Hello from Stagefile".utf8)
            guard let range = expected.range(of: marker) else {
                throw AppTerminalError("Tutorial message missing")
            }
            expected.replaceSubrange(range, with: Data("Hello after an edit".utf8))
        }
        try NativeTutorialImage.require(
            try Data(contentsOf: file) == expected,
            "Tutorial source bytes differ"
        )
        let manifest = "wendy.json"
        guard
            var wanted = try JSONSerialization.jsonObject(
                with: NativeTutorialImage.strictJSON(
                    Data(contentsOf: example.appendingPathComponent(manifest))
                )
            ) as? [String: Any]
        else {
            throw AppTerminalError("Invalid tutorial manifest")
        }
        wanted["appId"] = app
        let actual = try JSONSerialization.jsonObject(
            with: NativeTutorialImage.strictJSON(
                Data(contentsOf: url.appendingPathComponent(manifest))
            )
        )
        try NativeTutorialImage.require(
            try JSONSerialization.data(withJSONObject: wanted, options: .sortedKeys)
                == JSONSerialization.data(withJSONObject: actual, options: .sortedKeys),
            "Tutorial manifest differs"
        )
        let requirements = "requirements.txt"
        try NativeTutorialImage.require(
            try Data(contentsOf: url.appendingPathComponent(requirements))
                == Data(contentsOf: example.appendingPathComponent(requirements)),
            "Tutorial dependency bytes differ"
        )
        return (file, expected)
    }

    func observe(
        phase: Phase,
        identity: String,
        contract: SourceBuildFixture.NativeLayerContract
    ) async throws -> Snapshot {
        guard cli.machine.isLocal, cli.machine.os == .linux,
            let home = cli.env["HOME"], let work = cli.workingDirectory,
            let tmp = cli.env["TMPDIR"],
            [home, work, tmp].allSatisfy({ $0.hasPrefix("/") && $0 != "/" }),
            app.hasPrefix("e2e-src-"),
            UUID(uuidString: String(app.dropFirst(8)))?.uuidString.lowercased()
                == String(app.dropFirst(8))
        else {
            throw AppTerminalError(
                "Native Stagefile observation requires its local Linux scenario and scoped app"
            )
        }
        let proc = try ProcessIdentity(identity)
        let scratch = URL(fileURLWithPath: tmp).appendingPathComponent(
            "tutorial-observer-" + UUID().uuidString
        )
        let fm = FileManager.default
        try fm.createDirectory(
            at: scratch,
            withIntermediateDirectories: false,
            attributes: [.posixPermissions: 0o700]
        )
        defer {
            do { try fm.removeItem(at: scratch) } catch {
                Issue.record(error, "Remove native tutorial observation files")
            }
        }
        let ref = "docker.io/library/" + app + ":latest"
        let container = try await row("containers", app)
        let imageRow = try await row("images", ref)
        guard container.count > 1, container[1] == Substring(ref), imageRow.count > 2 else {
            throw AppTerminalError("Unexpected deployed tutorial image binding")
        }
        let manifestDigest = String(imageRow[2])
        try NativeTutorialImage.requireDigest(manifestDigest)
        let get = ["ctr", "-n", "default", "content", "get"]
        let manifestBytes = try await Self.contentBytes(
            cli,
            command: get + [manifestDigest],
            at: scratch.appendingPathComponent("manifest.json")
        )
        try NativeTutorialImage.require(
            try NativeTutorialImage.digest(manifestBytes) == manifestDigest,
            "Deployed manifest digest differs"
        )
        let manifest = try NativeTutorialImage.manifest(manifestBytes)
        try NativeTutorialImage.requireDigest(manifest.config.digest)
        let configBytes = try await Self.contentBytes(
            cli,
            command: get + [manifest.config.digest],
            at: scratch.appendingPathComponent("config.json")
        )
        try NativeTutorialImage.check(configBytes, descriptor: manifest.config)
        let deployed = try NativeTutorialImage.Configuration(configBytes)
        if contract == .deployedRuntime {
            let health = try deployed.declaredHealthcheck()
            let uid = try proc.effectiveUID()
            try await record(
                ["hasDeclaredHealthcheck": health, "effectiveUID": uid],
                at: scratch.appendingPathComponent("identity.json")
            )
            #expect(health, "The deployed image must retain the Stagefile healthcheck")
            #expect(uid == 65532, "The app must run as the declared image user")
        }
        let (source, expected) = try expectInput(URL(fileURLWithPath: work), phase: phase)
        let mode = try Self.mode(source)
        var layout: NativeTutorialImage.Layout?
        if phase != .recipe {
            let path = URL(fileURLWithPath: home).appendingPathComponent(
                "cache-" + app + "/wendy/ocilayout/" + app + "-linux_arm64"
            )
            let cached = try AppsFixtureFiles.withDirectory(cli, path: path.path) {
                try NativeTutorialImage.cached($0)
            }
            try NativeTutorialImage.require(
                deployed.diffIDs == cached.diffIDs,
                "Controller and deployed filesystem diff IDs differ"
            )
            try await NativeTutorialArchive.verify(
                cached.appBytes,
                compressed: true,
                diffID: try #require(cached.diffIDs.last),
                source: expected,
                mode: mode,
                cli: cli,
                scratch: scratch
            )
            layout = cached.layout
        }
        let config = try deployed.comparable(recipeEdit: phase == .recipe)
        let running = proc.directory.appendingPathComponent("root/app/app.py")
        let attrs = try fm.attributesOfItem(atPath: running.path)
        try NativeTutorialImage.require(
            try Self.mode(running) == mode && attrs[.ownerAccountID] as? NSNumber == 0
                && attrs[.groupOwnerAccountID] as? NSNumber == 0
                && Data(contentsOf: running) == expected,
            "Running source metadata or bytes differ"
        )
        let entries = try Data(contentsOf: proc.directory.appendingPathComponent("environ")).split(
            separator: 0
        )
        func env(_ key: String) -> [Data] {
            entries.filter { $0.starts(with: key.utf8) }.map { Data($0) }
        }
        try NativeTutorialImage.require(
            env("PYTHONUNBUFFERED=") == [Data("PYTHONUNBUFFERED=1".utf8)]
                && env("LESSON_REVISION=")
                    == (phase == .recipe ? [Data("LESSON_REVISION=2".utf8)] : []),
            "Running process environment differs"
        )
        try proc.verify()
        if contract == .deployedRuntime {
            try NativeTutorialImage.require(
                try deployed.declaredHealthcheck(),
                "Deployed image lost the declared healthcheck"
            )
        } else {
            let layer = try #require(manifest.layers.last)
            try NativeTutorialImage.requireDigest(layer.digest)
            let file = scratch.appendingPathComponent("deployed-layer")
            let bytes = try await Self.contentBytes(cli, command: get + [layer.digest], at: file)
            try NativeTutorialImage.check(bytes, descriptor: layer)
            try await NativeTutorialArchive.verify(
                bytes,
                compressed: bytes.starts(with: [0x1f, 0x8b]),
                diffID: try #require(deployed.diffIDs.last),
                source: expected,
                mode: mode,
                cli: cli,
                scratch: scratch
            )
        }
        let payload = try NativeTutorialImage.digest(expected)
        let cached: Any =
            layout.map { value -> [String: Any] in
                [
                    "manifest": value.manifest, "depsHash": value.depsHash,
                    "appLayer": value.appLayer,
                    "dependencies": value.dependencies,
                    "runtimeConfig": String(decoding: value.runtimeConfig, as: UTF8.self),
                ]
            } as Any? ?? NSNull()
        try await record(
            [
                "deviceManifest": manifestDigest, "payload": payload,
                "runtimeConfig": String(decoding: config, as: UTF8.self), "layout": cached,
            ],
            at: scratch.appendingPathComponent("snapshot.json")
        )
        return Snapshot(
            deviceManifest: manifestDigest,
            payload: payload,
            runtimeConfig: config,
            layout: layout
        )
    }
}
