#if os(Windows)
    import Foundation
    import Testing
    @testable import SwiftE2ETestingCLI

    @Suite
    struct LimitedAuthWindowsTests {
        @Test
        func `copies the exact bytes of a dedicated synthetic profile`() throws {
            let root = FileManager.default.temporaryDirectory
                .appendingPathComponent("wendy-limited-auth-\(UUID().uuidString)")
            defer { try? FileManager.default.removeItem(at: root) }
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)

            let home = root.appendingPathComponent("home", isDirectory: true)
            let source = root.appendingPathComponent("dedicated.json")
            let destination = home.appendingPathComponent(".wendy/config.json")
            let personal = destination
            let input = Data("  {\"auth\":[{}],\"note\":\"synthetic\"}\r\n".utf8)
            try input.write(to: source)

            let fixture = try LimitedAuthFixture(source: source, personalConfig: personal)
            try fixture.copy(to: destination)

            #expect(try Data(contentsOf: destination) == input)
            #expect(throws: (any Error).self) { try fixture.copy(to: source) }
        }

        @Test
        func `refuses persistent credentials before creating an output`() throws {
            let root = FileManager.default.temporaryDirectory
                .appendingPathComponent("wendy-limited-auth-\(UUID().uuidString)")
            defer { try? FileManager.default.removeItem(at: root) }
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)

            let source = root.appendingPathComponent("synthetic.json")
            let personal = root.appendingPathComponent("personal.json")
            let destination = root.appendingPathComponent("private/config.json")
            try Data(#"{"nested":[{"RegistryPrivateKey":"synthetic"}]}"#.utf8).write(to: source)

            #expect(throws: (any Error).self) {
                try LimitedAuthFixture(source: source, personalConfig: personal)
            }
            #expect(!FileManager.default.fileExists(atPath: destination.path))
        }

        @Test
        func `refuses the personal profile and preserves an existing destination`() throws {
            let root = FileManager.default.temporaryDirectory
                .appendingPathComponent("wendy-limited-auth-\(UUID().uuidString)")
            defer { try? FileManager.default.removeItem(at: root) }
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)

            let personal = root.appendingPathComponent(".wendy/config.json")
            let dedicated = root.appendingPathComponent("dedicated.json")
            let destination = root.appendingPathComponent("existing.json")
            try FileManager.default.createDirectory(
                at: personal.deletingLastPathComponent(),
                withIntermediateDirectories: false
            )
            try Data(#"{"auth":[]}"#.utf8).write(to: personal)
            try Data("{}".utf8).write(to: dedicated)
            let prior = Data("keep".utf8)
            try prior.write(to: destination)

            #expect(throws: (any Error).self) {
                try LimitedAuthFixture(source: personal, personalConfig: personal)
            }
            let fixture = try LimitedAuthFixture(source: dedicated, personalConfig: personal)
            #expect(throws: (any Error).self) { try fixture.copy(to: personal) }
            try fixture.copy(to: destination)
            #expect(try Data(contentsOf: destination) == Data("{}".utf8))
            #expect(try Data(contentsOf: personal) == Data(#"{"auth":[]}"#.utf8))
        }
    }
#endif
