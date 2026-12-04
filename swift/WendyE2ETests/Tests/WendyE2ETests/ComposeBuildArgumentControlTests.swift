import Foundation
import Testing
import WendyE2ETesting

@Suite
struct ComposeBuildArgumentControlTests {
    typealias Fixture = ComposeBuildArguments

    func records(_ values: [String: String], pid: Int) -> [String: Fixture.Service] {
        var result: [String: Fixture.Service] = [:]
        for (index, role) in values.keys.sorted().enumerated() {
            let value = values[role]!
            result[role] = .init(
                process: .init(
                    pid: pid + index,
                    birth: UInt64(pid),
                    instance: UUID(),
                    version: role + ":" + value
                ),
                image: "\(role)-\(pid)",
                release: Data(value.utf8)
            )
        }
        return result
    }

    @Test func bakedBytesAndReplacement() throws {
        let original = records(Fixture.defaults, pid: 10)
        let values = Fixture.defaults.mapValues { _ in Fixture.override }
        let final = records(values, pid: 20)
        try Fixture.verify(original, expected: Fixture.defaults)
        try Fixture.verify(final, expected: values)
        try Fixture.verifyRebuilt(final, after: original)
        let a = final["greeter"]!
        let b = final["reporter"]!
        let old = original["reporter"]!
        func change(_ record: Fixture.Service) -> [String: Fixture.Service] {
            ["greeter": a, "reporter": record]
        }
        for truncated in ["discard", "rc", "rc 2", "rc 2,a", Fixture.override + "\n"] {
            #expect(throws: AppTerminalError.self) {
                try Fixture.verify(
                    change(
                        .init(process: b.process, image: b.image, release: Data(truncated.utf8))
                    ),
                    expected: values
                )
            }
        }
        #expect(throws: AppTerminalError.self) {
            try Fixture.verify(["greeter": a], expected: values)
        }
        for (pid, instance, version, image) in [
            (a.process.pid, b.process.instance, b.process.version, b.image),
            (b.process.pid, a.process.instance, b.process.version, b.image),
            (b.process.pid, b.process.instance, a.process.version, b.image),
            (b.process.pid, b.process.instance, b.process.version, a.image),
        ] {
            let service = Fixture.Service(
                process: .init(
                    pid: pid,
                    birth: b.process.birth,
                    instance: instance,
                    version: version
                ),
                image: image,
                release: b.release
            )
            #expect(throws: AppTerminalError.self) {
                try Fixture.verify(change(service), expected: values)
            }
        }
        for (pid, birth, instance, image) in [
            (old.process.pid, old.process.birth, b.process.instance, b.image),
            (b.process.pid, b.process.birth, old.process.instance, b.image),
            (b.process.pid, b.process.birth, b.process.instance, old.image),
        ] {
            let service = Fixture.Service(
                process: .init(
                    pid: pid,
                    birth: birth,
                    instance: instance,
                    version: b.process.version
                ),
                image: image,
                release: b.release
            )
            #expect(throws: AppTerminalError.self) {
                try Fixture.verifyRebuilt(change(service), after: original)
            }
        }
    }

    @Test func exactServiceImageAndTasks() throws {
        let app = "fixture"
        let role = "greeter"
        let ref = "localhost:5000/fixture-greeter:latest"
        let digest = "sha256:" + String(repeating: "a", count: 64)
        let row = ref + " manifest " + digest
        let header = "REF TYPE DIGEST SIZE PLATFORMS LABELS\n"
        let labels = ["sh.wendy/app.id": app, "sh.wendy/service": role]
        let valid = Fixture.Info(ID: app + "_" + role, Image: ref, Labels: labels)
        #expect(try Fixture.image(info: valid, rows: header + row, app: app, role: role) == digest)
        for info in [
            Fixture.Info(ID: "peer", Image: ref, Labels: labels),
            .init(ID: valid.ID, Image: "other/" + ref, Labels: labels),
            .init(
                ID: valid.ID,
                Image: ref,
                Labels: ["sh.wendy/app.id": app, "sh.wendy/service": "reporter"]
            ),
        ] {
            #expect(throws: AppTerminalError.self) {
                try Fixture.image(info: info, rows: header + row, app: app, role: role)
            }
        }
        for line in [
            "elsewhere/" + row, row.replacingOccurrences(of: "sha256:", with: "broken:"),
            row + "\n" + row,
        ] {
            #expect(throws: AppTerminalError.self) {
                try Fixture.image(info: valid, rows: header + line, app: app, role: role)
            }
        }
        let tasks =
            "TASK PID STATUS\nfixture_greeter 12 RUNNING\nfixture_reporter 14 RUNNING\npeer_web 22 RUNNING"
        let roles = Set(Fixture.defaults.keys)
        #expect(
            try HTTPAppFixture.managedServicePIDs(tasks, app: app, roles: roles) == [
                "greeter": 12, "reporter": 14,
            ]
        )
        for table in [
            tasks.replacingOccurrences(of: "14", with: "12"),
            tasks.replacingOccurrences(of: "12", with: "0"),
            tasks.replacingOccurrences(of: "fixture_reporter", with: "foreign_web"),
            tasks + "\nfixture 8 RUNNING",
            tasks.replacingOccurrences(of: "RUNNING", with: "STOPPED"),
            tasks + "\nfixture_reporter 17 RUNNING",
        ] {
            #expect(throws: AppTerminalError.self) {
                try HTTPAppFixture.managedServicePIDs(table, app: app, roles: roles)
            }
        }
    }

    @Test(.enabled(if: WendyE2EEnvironment.cliBinDirectory != nil, "Requires Wendy CLI"))
    func generatedProjectParsesWithCLI() async throws {
        #if os(macOS) || os(Linux)
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? FileManager.default.removeItem(at: directory) }
            try Fixture.prepare(
                at: directory,
                app: "fixture",
                ports: ["greeter": 11001, "reporter": 11002]
            )
            let yaml = directory.appendingPathComponent("compose.yml")
            let session = try await WendyE2ESession.begin(for: .current)
            let binary = URL(fileURLWithPath: try #require(WendyE2EEnvironment.cliBinDirectory))
                .appendingPathComponent("wendy").path
            let args = [
                "HOME=" + directory.path,
                "WENDY_CONFIG_DIR=" + directory.appendingPathComponent(".config").path,
                "WENDY_SECRET_STORE=file",
                "WENDY_ANALYTICS=false", "WENDY_NO_UPDATE_CHECK=1", binary, "--json", "project",
                "validate", directory.path,
            ]
            let valid = try await session.run(
                executable: "/usr/bin/env",
                arguments: args,
                timeoutSeconds: 10,
                requireUTF8: true
            )
            try valid.requireSuccess()
            struct Validation: Decodable { let valid: Bool }
            #expect(try JSONDecoder().decode(Validation.self, from: Data(valid.stdout.utf8)).valid)
            let source = try String(contentsOf: yaml, encoding: .utf8)
            let invalid = source.replacingOccurrences(of: "./greeter", with: #".\/greeter"#)
            try #require(invalid != source)
            try Data(invalid.utf8).write(to: yaml)
            let bad = try await session.run(
                executable: "/usr/bin/env",
                arguments: args,
                timeoutSeconds: 10,
                requireUTF8: true
            )
            #expect(
                bad.status.exitCode == 1 && bad.readableStderr.contains("parsing compose.yml")
                    && bad.readableStderr.contains("unknown escape character")
            )
        #endif
    }

    @Test func projectInputsAndArguments() throws {
        #if os(macOS) || os(Linux)
            let project = FileManager.default.temporaryDirectory.appendingPathComponent(
                UUID().uuidString
            )
            try FileManager.default.createDirectory(at: project, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: project) }
            let app = try HTTPAppFixture(
                device: HTTPAppFixture.managedSelector,
                mode: .sourceBuild,
                managedPort: 11001
            )
            try Fixture.prepare(
                at: project,
                app: app.app,
                ports: ["greeter": 11001, "reporter": 11002]
            )
            let compose =
                try JSONSerialization.jsonObject(
                    with: Data(contentsOf: project.appendingPathComponent("compose.yml"))
                ) as? [String: Any]
            let yaml = try String(
                contentsOf: project.appendingPathComponent("compose.yml"),
                encoding: .utf8
            )
            #expect(!yaml.contains(#"\/"#))
            let services = try #require(compose?["services"] as? [String: [String: Any]])
            for (role, defaultValue) in Fixture.defaults {
                let build = try #require(services[role]?["build"] as? [String: Any])
                #expect(build["args"] as? [String: String] == ["RELEASE": defaultValue])
                let payload = role + "/" + role + ".py"
                #expect(
                    try Data(contentsOf: project.appendingPathComponent(payload))
                        == Data(
                            contentsOf: HTTPAppFixture.supportDirectory.deletingLastPathComponent()
                                .appendingPathComponent("compose-hello/" + payload)
                        )
                )
            }
            let args = Fixture.arguments(app: app, directory: project, overrideRelease: false)
            #expect(
                Fixture.arguments(app: app, directory: project, overrideRelease: true) == args + [
                    "--build-arg", "RELEASE=discard", "--build-arg", "RELEASE=rc 2,a=b",
                ]
            )
            let baseline = try Fixture.inputs(project)
            let peer = Fixture.Process(pid: 25, birth: 123, instance: UUID(), version: "1.0.0")
            let current = try Fixture.inputs(project)
            try Fixture.requireUnchanged(
                baseline: baseline,
                current: current,
                peer: peer,
                currentPeer: peer
            )
            #expect(throws: AppTerminalError.self) {
                try Fixture.requireUnchanged(
                    baseline: baseline,
                    current: current,
                    peer: peer,
                    currentPeer: .init(
                        pid: peer.pid,
                        birth: 124,
                        instance: UUID(),
                        version: peer.version
                    )
                )
            }
            try Data("changed".utf8).write(to: project.appendingPathComponent("greeter/greeter.py"))
            #expect(throws: AppTerminalError.self) {
                try Fixture.requireUnchanged(
                    baseline: baseline,
                    current: Fixture.inputs(project),
                    peer: peer,
                    currentPeer: peer
                )
            }
        #endif
    }
}
