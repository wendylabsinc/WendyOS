#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    @testable import SwiftE2ETestingCLI

    @Suite
    struct LimitedAuthTests {
        private func invoke(
            _ home: URL,
            _ source: URL,
            _ destination: URL? = nil
        ) async throws
            -> WendyE2EShellResult
        {
            let session = try await WendyE2ESession.begin(for: .current)
            let tool = URL(fileURLWithPath: try WendyE2ESession.processRunnerPath())
                .deletingLastPathComponent().appendingPathComponent("swift-e2e-testing")
            return try await session.run(
                executable: tool.path,
                arguments: ["_limited-auth", source.path] + (destination.map { [$0.path] } ?? []),
                environment: ["HOME": home.path, "PATH": "/usr/bin:/bin", "TMPDIR": home.path],
                timeoutSeconds: 5,
                recording: .privateCommand
            )
        }

        private func refused(_ result: WendyE2EShellResult) {
            #expect(result.status.exitCode == 1 && !result.timedOut)
            #expect(result.stdout.isEmpty)
            #expect(
                result.stderr
                    == "Use a dedicated single-account fixture without refresh or registry credentials.\n"
            )
        }

        @Test(arguments: [
            "{}\n",
            "{\r\n \"auth\" : [], \"unused\" : [true, null] } \r\n",
            #" { "aUth": [{ "name": "\u006fne", "note": "é, \":\"" }], "nested": {"x":1e1} } "#,
        ])
        func `validation is silent and private copies retain all input bytes`(
            json: String
        ) async throws {
            let home = try CoverageIO.temporaryDirectory()
            let files = FileManager.default
            defer { try? files.removeItem(at: home) }
            let source = home.appendingPathComponent("dedicated source.json")
            let parent = home.appendingPathComponent("run/fixture")
            let destination = parent.appendingPathComponent("config.json")
            let unrelated = home.appendingPathComponent("keep")
            let input = Data(json.utf8)
            try input.write(to: source)
            try Data("keep".utf8).write(to: unrelated)
            let check = try await invoke(home, source)
            #expect(check.status.exitCode == 0 && check.stdout.isEmpty && check.stderr.isEmpty)
            #expect(!files.fileExists(atPath: home.appendingPathComponent("run").path))
            for replace in [false, true] {
                if replace {
                    try Data("previous fixture".utf8).write(to: destination)
                    try files.setAttributes(
                        [.posixPermissions: 0o644],
                        ofItemAtPath: destination.path
                    )
                }
                let copy = try await invoke(home, source, destination)
                try #require(
                    copy.status.exitCode == 0 && copy.stdout.isEmpty && copy.stderr.isEmpty
                )
                #expect(try Data(contentsOf: destination) == input)
                for dir in [parent, parent.deletingLastPathComponent()] {
                    #expect(
                        try files.attributesOfItem(atPath: dir.path)[.posixPermissions] as? Int
                            == 0o700
                    )
                }
                #expect(
                    try files.attributesOfItem(atPath: destination.path)[.posixPermissions] as? Int
                        == 0o600
                )
            }
            #expect(try Data(contentsOf: source) == input)
            #expect(try Data(contentsOf: unrelated) == Data("keep".utf8))
        }

        @Test(arguments: [
            "[]", "{broken", #"{"auth":[{},{}]}"#, #"{"auth":{}}"#, #"{"auth":[],"AUTH":[]}"#,
            #"{"other":[{"rEFreshToken":"synthetic"}]}"#,
            #"{"other":[[{"registryKeyId":null}]]}"#, #"{"registryPrivateKey":""}"#,
            #"{"x":{"refreshToken":"synthetic"},"x":{}}"#, #"{"auth":[{},{}],"au\u0074h":[]}"#,
            #"{"auth":[],}"#, #"{"nested":[{"refreſhToken":null}]}"#,
        ])
        func `invalid fixtures leave fresh and existing destinations untouched`(
            json: String
        ) async throws {
            let home = try CoverageIO.temporaryDirectory()
            let files = FileManager.default
            defer { try? files.removeItem(at: home) }
            let source = home.appendingPathComponent("synthetic input")
            let destination = home.appendingPathComponent("keep")
            let fresh = home.appendingPathComponent("new/config.json")
            let prior = Data("existing".utf8)
            try Data(json.utf8).write(to: source)
            try prior.write(to: destination)
            for target: URL? in [nil, fresh, destination] {
                try await refused(invoke(home, source, target))
            }
            #expect(!files.fileExists(atPath: fresh.deletingLastPathComponent().path))
            #expect(try Data(contentsOf: destination) == prior)
        }

        @Test func `private copies preserve the JSON byte encoding`() async throws {
            let home = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: home) }
            let source = home.appendingPathComponent("source")
            let destination = home.appendingPathComponent("copy")
            for encoding: String.Encoding in [
                .utf8, .utf16LittleEndian, .utf16BigEndian, .utf32LittleEndian, .utf32BigEndian,
            ] {
                for bom in ["", "\u{FEFF}"] {
                    let bytes = try #require(
                        (bom + #" { "auth": [{}], "note": "é" }"#).data(using: encoding)
                    )
                    try bytes.write(to: source)
                    let result = try await invoke(home, source, destination)
                    try #require(
                        result.status.isSuccess,
                        "encoding \(encoding) with prefix \(bom.utf8.count)"
                    )
                    #expect(try Data(contentsOf: destination) == bytes)
                    let invalid = try #require((bom + #"{"auth":[{},{}]}"#).data(using: encoding))
                    try invalid.write(to: source)
                    try await refused(invoke(home, source, destination))
                    #expect(try Data(contentsOf: destination) == bytes)
                }
            }
        }

        @Test func `personal input and output aliases are refused before copying`() async throws {
            let home = try CoverageIO.temporaryDirectory()
            let files = FileManager.default
            defer { try? files.removeItem(at: home) }
            let personal = home.appendingPathComponent(".wendy/config.json")
            let source = home.appendingPathComponent("dedicated")
            let destination = home.appendingPathComponent("temporary/config.json")
            try files.createDirectory(
                at: personal.deletingLastPathComponent(),
                withIntermediateDirectories: false
            )
            let privateBytes = Data("{ \"auth\": [] }\n".utf8)
            try privateBytes.write(to: personal)
            try Data("{}".utf8).write(to: source)
            let hard = home.appendingPathComponent("alias")
            let link = home.appendingPathComponent("symlink")
            try files.linkItem(at: personal, to: hard)
            try files.createSymbolicLink(at: link, withDestinationURL: personal)
            for path in [personal, hard, link] {
                try await refused(invoke(home, path))
                try await refused(invoke(home, path, destination))
                try await refused(invoke(home, source, path))
            }
            let missing = home.appendingPathComponent("absent")
            try await refused(invoke(home, missing, destination))
            let dangling = home.appendingPathComponent("dangling")
            try files.createSymbolicLink(at: dangling, withDestinationURL: missing)
            try await refused(invoke(home, source, dangling))
            #expect(try files.destinationOfSymbolicLink(atPath: dangling.path) == missing.path)
            #expect(!files.fileExists(atPath: missing.path))
            try await refused(invoke(home, source, source))
            try files.removeItem(at: hard)
            try files.linkItem(at: source, to: hard)
            try await refused(invoke(home, source, hard))
            #expect(!files.fileExists(atPath: destination.deletingLastPathComponent().path))
            #expect(try Data(contentsOf: personal) == privateBytes)
            #expect(try Data(contentsOf: source) == Data("{}".utf8))
        }

        @Test func `a copied fixture uses exactly the bytes already checked`() async throws {
            let home = try CoverageIO.temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: home) }
            let source = home.appendingPathComponent("source")
            let destination = home.appendingPathComponent("run/config.json")
            let checked = Data("{ \"auth\" : [ {} ] }\n".utf8)
            try checked.write(to: source)
            let fixture = try LimitedAuthFixture(
                source: source,
                personalConfig: home.appendingPathComponent(".wendy/config.json")
            )
            try Data(#"{"refreshToken":"synthetic"}"#.utf8).write(to: source, options: .atomic)
            try fixture.copy(to: destination)
            #expect(try Data(contentsOf: destination) == checked)
            try await refused(invoke(home, source, destination))
            #expect(try Data(contentsOf: destination) == checked)
        }
    }
#endif
