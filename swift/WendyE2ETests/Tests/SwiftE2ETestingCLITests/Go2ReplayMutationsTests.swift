import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2ReplayMutationsTests {
    @Test
    func `stages only exact changed Go sources and overlay mappings`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let original = try fixture.sourceBytes()

        let receipts = try MediaSourceMutations.prepare(
            repository: fixture.repository,
            output: fixture.output
        )

        #expect(receipts.map(\.name) == ["old-cdr", "wrong-format", "empty-camera-label"])
        #expect(
            receipts.map(\.expectedError) == [
                "Go2 resolution H264 decode failed:",
                "Go2 writer kernel format is not H264 640x360",
                "Go2 camera entitlement did not retain active consumer",
            ]
        )
        #expect(receipts[2].sourcePaths.count == 2)
        #expect(try fixture.sourceBytes() == original)
        #expect(
            Set(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path)) == [
                "old-cdr.go", "old-cdr.json", "wrong-format.go", "wrong-format.json",
                "empty-camera-label.go", "empty-camera-label-helpers.go",
                "empty-camera-label.json",
            ]
        )

        #expect(
            try String(
                contentsOf: fixture.output.appendingPathComponent("old-cdr.go"),
                encoding: .utf8
            )
                == "before\ndata, width, height, err := decodeGo2FrontVideo(payload)\n\t\treturn Frame{Data: data, Width: width, Height: height, Codec: CodecMJPEG}, err\nafter\n"
        )
        #expect(
            try String(
                contentsOf: fixture.output.appendingPathComponent("empty-camera-label-helpers.go"),
                encoding: .utf8
            )
                == "before\nv = \"\"\nafter\n"
        )

        let overlayURL = fixture.output.appendingPathComponent("empty-camera-label.json")
        let object = try #require(
            JSONSerialization.jsonObject(with: Data(contentsOf: overlayURL))
                as? [String: [String: String]]
        )
        #expect(object["Replace"]?.count == 2)
        #expect(
            object["Replace"]?[fixture.sourceURL("go/internal/shared/appconfig/annotation.go").path]
                == fixture.output.appendingPathComponent("empty-camera-label.go").path
        )
    }

    @Test
    func `stages exact lite camera mutation overlays`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let original = try fixture.sourceBytes()

        let receipts = try MediaSourceMutations.prepare(
            repository: fixture.repository,
            output: fixture.output,
            suite: "lite-camera"
        )

        #expect(receipts.map(\.name) == ["combined-setup-budget", "no-kernel-pixels"])
        #expect(
            receipts.map(\.expectedError) == [
                "Lite stream ended before kernel camera became live:",
                "V4L2 consumer did not decode ten frames:",
            ]
        )
        #expect(try fixture.sourceBytes() == original)
        #expect(
            Set(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path)) == [
                "combined-setup-budget.go", "combined-setup-budget.json",
                "no-kernel-pixels.go", "no-kernel-pixels.json",
            ]
        )
        #expect(
            try String(
                contentsOf: fixture.output.appendingPathComponent("combined-setup-budget.go"),
                encoding: .utf8
            )
                == "before\nif connector, ok := tr.(interface{ Connect(context.Context) error }); false && ok {\nafter\n"
        )
        #expect(
            try String(
                contentsOf: fixture.output.appendingPathComponent("no-kernel-pixels.go"),
                encoding: .utf8
            )
                == "before\nreturn v4l2PixFmtH264, nil\n\tdata := []byte(nil)\nafter\n"
        )
    }

    @Test
    func `stages exact V4L2 ledger mutation overlay`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let original = try fixture.sourceBytes()

        let receipts = try MediaSourceMutations.prepare(
            repository: fixture.repository,
            output: fixture.output,
            suite: "v4l2-ledger"
        )

        #expect(receipts.map(\.name) == ["receipt-time"])
        #expect(
            receipts.map(\.expectedError)
                == ["V4L2 sample identity does not resolve in recorded camera index:"]
        )
        #expect(try fixture.sourceBytes() == original)
        #expect(
            Set(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path)) == [
                "receipt-time.go", "receipt-time.json",
            ]
        )
        #expect(
            try String(
                contentsOf: fixture.output.appendingPathComponent("receipt-time.go"),
                encoding: .utf8
            )
                == "before\nreturn stampWithSampleID(uint64(f.receiptBootNanos / 1000))\nafter\n"
        )
    }

    @Test
    func `rejects an unknown mutation suite before writing output`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()

        #expect(throws: (any Error).self) {
            try MediaSourceMutations.prepare(
                repository: fixture.repository,
                output: fixture.output,
                suite: "unknown"
            )
        }
        #expect(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path).isEmpty)
    }

    @Test
    func `rejects source drift before creating that mutation output`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        try "changed site\n".write(
            to: fixture.sourceURL("go/internal/agent/ros2camera/frame.go"),
            atomically: true,
            encoding: .utf8
        )

        #expect(throws: (any Error).self) {
            try MediaSourceMutations.prepare(repository: fixture.repository, output: fixture.output)
        }
        #expect(
            !FileManager.default.fileExists(
                atPath: fixture.output.appendingPathComponent("old-cdr.go").path
            )
        )
        #expect(
            !FileManager.default.fileExists(
                atPath: fixture.output.appendingPathComponent("old-cdr.json").path
            )
        )
    }

    @Test
    func `refuses to overwrite a staged source`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let staged = fixture.output.appendingPathComponent("old-cdr.go")
        try Data("keep".utf8).write(to: staged)

        #expect(throws: (any Error).self) {
            try MediaSourceMutations.prepare(repository: fixture.repository, output: fixture.output)
        }
        #expect(try Data(contentsOf: staged) == Data("keep".utf8))
    }

    @Test
    func `rejects symlinked and in-repository output directories`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let alias = fixture.temporaryRoot.appendingPathComponent("run-link", isDirectory: true)
        try FileManager.default.createSymbolicLink(at: alias, withDestinationURL: fixture.output)

        #expect(throws: (any Error).self) {
            try MediaSourceMutations.prepare(repository: fixture.repository, output: alias)
        }
        #expect(throws: (any Error).self) {
            try MediaSourceMutations.prepare(
                repository: fixture.repository,
                output: fixture.repository.appendingPathComponent("run", isDirectory: true)
            )
        }
        #expect(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path).isEmpty)
    }

    private struct Fixture {
        let repository: URL
        let output: URL
        let temporaryRoot: URL

        init() throws {
            temporaryRoot = FileManager.default.temporaryDirectory
                .appendingPathComponent(
                    "go2-replay-mutations-\(UUID().uuidString)",
                    isDirectory: true
                )
            repository = temporaryRoot.appendingPathComponent("repo", isDirectory: true)
            output = temporaryRoot.appendingPathComponent("run", isDirectory: true)
            try FileManager.default.createDirectory(
                at: repository,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
            try FileManager.default.createDirectory(
                at: output,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
        }

        func writeSources() throws {
            for path in [
                "go/internal/agent/ros2camera/frame.go",
                "go/internal/agent/ros2camera/writer_linux.go",
                "go/internal/shared/appconfig/annotation.go",
                "go/internal/agent/containerd/helpers.go",
                "go/internal/agent/mcusource/supervisor.go",
                "go/internal/agent/services/camera_share_pump.go",
            ] {
                let url = sourceURL(path)
                try FileManager.default.createDirectory(
                    at: url.deletingLastPathComponent(),
                    withIntermediateDirectories: true
                )
                let body: String
                switch path {
                case "go/internal/agent/ros2camera/frame.go":
                    body = "before\nreturn decodeGo2Frame(payload)\nafter\n"
                case "go/internal/agent/ros2camera/writer_linux.go":
                    body = "before\nreturn v4l2PixFmtH264, nil\n\tdata := frame.Data\nafter\n"
                case "go/internal/shared/appconfig/annotation.go":
                    body = "before\nvalue = \"enabled=true\"\nafter\n"
                case "go/internal/agent/containerd/helpers.go":
                    body = "before\nv = \"present=true\"\nafter\n"
                case "go/internal/agent/mcusource/supervisor.go":
                    body =
                        "before\nif connector, ok := tr.(interface{ Connect(context.Context) error }); ok {\nafter\n"
                case "go/internal/agent/services/camera_share_pump.go":
                    body = "before\nreturn stampWithSampleID(f.sampleID)\nafter\n"
                default:
                    Issue.record("unexpected source fixture path: \(path)")
                    body = ""
                }
                try body.write(to: url, atomically: true, encoding: .utf8)
            }
        }

        func sourceBytes() throws -> [String: Data] {
            try Dictionary(
                uniqueKeysWithValues: [
                    "go/internal/agent/ros2camera/frame.go",
                    "go/internal/agent/ros2camera/writer_linux.go",
                    "go/internal/shared/appconfig/annotation.go",
                    "go/internal/agent/containerd/helpers.go",
                    "go/internal/agent/mcusource/supervisor.go",
                    "go/internal/agent/services/camera_share_pump.go",
                ].map { ($0, try Data(contentsOf: sourceURL($0))) }
            )
        }

        func sourceURL(_ path: String) -> URL {
            repository.appendingPathComponent(path)
        }

        func remove() {
            try? FileManager.default.removeItem(at: temporaryRoot)
        }
    }
}
