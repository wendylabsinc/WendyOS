import Foundation
import Testing
import WendyE2ETesting

@Suite
struct DockerTargetControlTests {
    private let app = "e2e-docker-" + UUID().uuidString.lowercased()

    @Test(.enabled(if: WendyE2EMachine.current.os != .windows, "Requires local POSIX Python"))
    func finiteSourceAndStreams() async throws {
        let session = try await WendyE2ESession.begin(for: .current)
        for revision in ["first", "second"] {
            let code = String(
                decoding: DockerTargetContract.source(app: app, revision: revision),
                as: UTF8.self
            )
            let result = try await session.run(
                executable: "/usr/bin/env",
                arguments: ["python3", "-c", code],
                timeoutSeconds: 5,
                requireUTF8: true
            )
            try result.requireSuccess()
            let out = "\(app):stdout:\(revision):one\n\(app):stdout:\(revision):two\n"
            let err = "\(app):stderr:\(revision)\n"
            #expect(result.stdout == out)
            #expect(result.stderr == err)
            for cli in [false, true] {
                func check(_ a: String, _ b: String) throws {
                    try DockerTargetContract.requireStreams(
                        stdout: a,
                        stderr: b,
                        app: app,
                        revision: revision,
                        cli: cli
                    )
                }
                try check(cli ? "Building...\n" + out : out, cli ? err + "Finished\n" : err)
                for (a, b) in [
                    (err, out), (out + out, err), (out, err + err), (out, ""),
                    (String(out.dropLast()), err),
                    (out, String(err.dropLast())),
                    (out.replacingOccurrences(of: app, with: "foreign"), err),
                    (out.replacingOccurrences(of: revision, with: "stale"), err),
                    (out.replacingOccurrences(of: "\n", with: "\r\n"), err),
                    (out.replacingOccurrences(of: "\n", with: "\r"), err),
                ] {
                    #expect(throws: AppTerminalError.self) { try check(a, b) }
                }
            }
        }
    }

    private func decoded<T: Decodable>(_ json: [String: Any]) throws -> T {
        try JSONDecoder().decode(T.self, from: JSONSerialization.data(withJSONObject: json))
    }

    @Test func imageIdentityAndLayerOrder() throws {
        let config: [String: Any] = [
            "Entrypoint": ["python3", "-u", "main.py"], "Cmd": [],
            "WorkingDir": "/app", "Labels": [DockerTargetContract.label: app],
        ]
        let image: [String: Any] = [
            "Id": "image", "Os": "linux", "Architecture": "arm64", "Config": config,
            "RootFS": ["Layers": ["base1", "base2", "app"]],
        ]
        let base: DockerTargetContract.Image = try decoded(
            image.merging(["RootFS": ["Layers": ["base1", "base2"]]]) { _, new in new }
        )
        func check(_ json: [String: Any]) throws {
            let value: DockerTargetContract.Image = try decoded(json)
            try value.requireTarget(app: app, base: base)
        }
        try check(image)
        var mutations: [[String: Any]] = [
            ["Os": "darwin"], ["Architecture": "amd64"],
            ["RootFS": ["Layers": ["base2", "base1", "app"]]],
        ]
        for edit: [String: Any] in [
            ["Entrypoint": ["false"]], ["Cmd": ["shell"]], ["Labels": [:]], ["WorkingDir": "/"],
        ] {
            mutations.append(["Config": config.merging(edit) { _, new in new }])
        }
        for edit in mutations {
            #expect(throws: AppTerminalError.self) {
                try check(image.merging(edit) { _, new in new })
            }
        }
    }

    @Test func finiteExitAndOwnership() throws {
        let state: [String: Any] = [
            "Status": "exited", "Running": false, "ExitCode": 0, "OOMKilled": false, "Error": "",
            "FinishedAt": "end",
        ]
        let config: [String: Any] = [
            "Image": app + ":latest",
            "Labels": [DockerTargetContract.label: app, "wendy.managed": "true"],
        ]
        let box: [String: Any] = [
            "Id": "new", "Name": "/" + app, "Image": "image", "Config": config,
            "Path": "python3", "Args": ["-u", "main.py"], "RestartCount": 0, "State": state,
        ]
        func check(_ json: [String: Any]) throws {
            let value: DockerTargetContract.Container = try decoded(json)
            try value.requireFinished(app: app, imageID: "image")
        }
        try check(box)
        var mutations: [[String: Any]] = [
            ["Image": "old"], ["Name": "/peer"], ["Path": "sh"], ["Args": []], ["RestartCount": 1],
        ]
        for edit: [String: Any] in [
            ["Image": "foreign"], ["Labels": [DockerTargetContract.label: app]],
            ["Labels": ["wendy.managed": "true"]],
        ] {
            mutations.append(["Config": config.merging(edit) { _, new in new }])
        }
        for edit: [String: Any] in [
            ["Running": true], ["ExitCode": 7], ["OOMKilled": true], ["Error": "failed"],
            ["FinishedAt": ""], ["Status": "created"],
        ] {
            mutations.append(["State": state.merging(edit) { _, new in new }])
        }
        for edit in mutations {
            #expect(throws: AppTerminalError.self) {
                try check(box.merging(edit) { _, new in new })
            }
        }
    }

    @Test func replacedAppAndUnchangedPeer() throws {
        func replacement(_ container: String, _ image: String, _ remaining: Set<String>) throws {
            try DockerTargetContract.requireReplacement(
                oldContainer: "first",
                oldImage: "image1",
                container: container,
                image: image,
                existing: remaining
            )
        }
        try replacement("second", "image2", ["second"])
        for (box, image, inventory) in [
            ("first", "image2", Set<String>()), ("second", "image1", []),
            ("second", "image2", ["first"]),
        ] {
            #expect(throws: AppTerminalError.self) { try replacement(box, image, inventory) }
        }
        let state: [String: Any] = ["Pid": 123, "Running": true, "StartedAt": "initial"]
        let original = try DockerTargetContract.Sentinel(id: "peer", image: "base", state: state)
        for (id, image, fields): (String, String, [String: Any]) in [
            ("new", "base", state), ("peer", "changed", state),
            ("peer", "base", state.merging(["Pid": 456]) { _, new in new }),
            ("peer", "base", state.merging(["Running": false]) { _, new in new }),
        ] {
            #expect(
                try DockerTargetContract.Sentinel(id: id, image: image, state: fields) != original
            )
        }
        #expect(
            try DockerTargetContract.Sentinel(id: "peer", image: "base", state: state) == original
        )
    }

    @Test func ownedInputsAndEdit() throws {
        #if os(macOS) || os(Linux)
            let fm = FileManager.default
            let scratch = fm.temporaryDirectory.resolvingSymlinksInPath().appendingPathComponent(
                UUID().uuidString
            )
            try fm.createDirectory(at: scratch, withIntermediateDirectories: false)
            defer { try? fm.removeItem(at: scratch) }
            let p = try DockerTargetProject(work: scratch)
            try p.populate()
            let baseline = try p.inputs()
            let file = p.project.appendingPathComponent("main.py")
            let outside = scratch.appendingPathComponent("outside")
            let first = DockerTargetContract.source(app: p.app, revision: "first")
            try first.write(to: outside)
            try fm.removeItem(at: file)
            for symbolic in [true, false] {
                if symbolic {
                    try fm.createSymbolicLink(at: file, withDestinationURL: outside)
                } else {
                    try fm.linkItem(at: outside, to: file)
                }
                #expect(throws: (any Error).self) { try p.edit(expectedInputs: baseline) }
                #expect(try Data(contentsOf: outside) == first)
                try fm.removeItem(at: file)
            }
            try first.write(to: file)
            let input = p.project.appendingPathComponent("unrelated.txt")
            let mode = try p.read(input).mode
            try fm.setAttributes([.posixPermissions: Int(mode | 0o4000)], ofItemAtPath: input.path)
            #expect(throws: AppTerminalError.self) { try p.edit(expectedInputs: baseline) }
            try fm.setAttributes([.posixPermissions: Int(mode)], ofItemAtPath: input.path)
            let moved = scratch.appendingPathComponent("other-project")
            try fm.moveItem(at: p.project, to: moved)
            try fm.createSymbolicLink(at: p.project, withDestinationURL: moved)
            #expect(throws: AppTerminalError.self) { try p.edit(expectedInputs: baseline) }
            try fm.removeItem(at: p.project)
            try fm.moveItem(at: moved, to: p.project)
            try p.edit(expectedInputs: baseline)
            #expect(try p.inputs() == baseline)
            #expect(
                try p.read(file).contents
                    == DockerTargetContract.source(app: p.app, revision: "second")
            )
            #expect(throws: AppTerminalError.self) { try p.edit(expectedInputs: baseline) }
            let original = scratch.appendingPathComponent("original")
            try fm.moveItem(at: p.root, to: original)
            try fm.createDirectory(at: p.root, withIntermediateDirectories: false)
            #expect(throws: AppTerminalError.self) { try p.remove() }
            try fm.removeItem(at: p.root)
            try fm.moveItem(at: original, to: p.root)
            try p.remove()
            #expect(try Data(contentsOf: outside) == first)
        #endif
    }
}
