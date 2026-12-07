import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct SensorLinkAudioPreparationTests {
    @Test
    func `stages the exact SensorLink and Lite microphone mutations`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let original = try fixture.sourceBytes()

        let builds = try SensorLinkAudioPreparation.prepare(
            repository: fixture.repository,
            output: fixture.output
        )

        #expect(
            builds.map(\.name) == [
                "services", "pipewire-only", "crossed-microphones", "lite-microphone",
                "lite-combined-budget", "lite-wrong-channel", "lite-no-pcm",
            ]
        )
        #expect(try fixture.sourceBytes() == original)
        let pipewireSource = try fixture.read("pipewire-only.go", under: fixture.output)
        let crossedSource = try fixture.read("crossed-microphones.go", under: fixture.output)
        let combinedBudgetSource = try fixture.read(
            "lite-combined-budget.go",
            under: fixture.output
        )
        let wrongChannelSource = try fixture.read("lite-wrong-channel.go", under: fixture.output)
        let noPCMSource = try fixture.read("lite-no-pcm.go", under: fixture.output)
        #expect(
            pipewireSource
                == "before\nif src, ok := sensorLinkCaptureSource(deviceID); false && ok {\nsecond\nif src, ok := sensorLinkCaptureSource(deviceID); ok {\nreturn captureSource{alsaDevice: fmt.Sprintf(\"plughw:%d,%d,%d\", card, device, sub)}, true\n"
        )
        #expect(
            crossedSource
                == "before\nif src, ok := sensorLinkCaptureSource(deviceID); ok {\nsecond\nif src, ok := sensorLinkCaptureSource(deviceID); ok {\nreturn captureSource{alsaDevice: fmt.Sprintf(\"plughw:%d,%d,%d\", card, device, (sub+1)%2)}, true\n"
        )
        #expect(
            combinedBudgetSource
                == "if connector, ok := tr.(interface{ Connect(context.Context) error }); false && ok {\n} else if aw := audioWriters[f.ChannelID]; aw != nil {\naw.WritePCM(f.Payload)\n"
        )
        #expect(
            wrongChannelSource
                == "if connector, ok := tr.(interface{ Connect(context.Context) error }); ok {\n} else if aw := audioWriters[f.ChannelID+1]; aw != nil {\naw.WritePCM(f.Payload)\n"
        )
        #expect(
            noPCMSource
                == "if connector, ok := tr.(interface{ Connect(context.Context) error }); ok {\n} else if aw := audioWriters[f.ChannelID]; aw != nil {\naw.WritePCM(nil)\n"
        )

        for name in [
            "pipewire-only", "crossed-microphones", "lite-combined-budget",
            "lite-wrong-channel", "lite-no-pcm",
        ] {
            let source =
                name.hasPrefix("lite-")
                ? "go/internal/agent/mcusource/supervisor.go"
                : "go/internal/agent/services/audio_service.go"
            #expect(
                try fixture.overlay("\(name).json")
                    == [
                        fixture.sourceURL(source).path: fixture.output.appendingPathComponent(
                            "\(name).go"
                        ).path
                    ]
            )
        }
    }

    @Test
    func `refuses source drift before writing any staged files`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        try "changed site\n".write(
            to: fixture.sourceURL("go/internal/agent/mcusource/supervisor.go"),
            atomically: true,
            encoding: .utf8
        )

        #expect(throws: (any Error).self) {
            try SensorLinkAudioPreparation.prepare(
                repository: fixture.repository,
                output: fixture.output
            )
        }
        #expect(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path).isEmpty)
    }

    @Test
    func `requires the original count for the two-site routing guard`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let url = fixture.sourceURL("go/internal/agent/services/audio_service.go")
        let source = try String(contentsOf: url, encoding: .utf8)
        try (source + "if src, ok := sensorLinkCaptureSource(deviceID); ok {\n").write(
            to: url,
            atomically: true,
            encoding: .utf8
        )

        #expect(throws: (any Error).self) {
            try SensorLinkAudioPreparation.prepare(
                repository: fixture.repository,
                output: fixture.output
            )
        }
        #expect(try FileManager.default.contentsOfDirectory(atPath: fixture.output.path).isEmpty)
    }

    @Test
    func `does not overwrite a mutation artifact`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.writeSources()
        let artifact = fixture.output.appendingPathComponent("pipewire-only.go")
        try Data("keep".utf8).write(to: artifact)

        #expect(throws: (any Error).self) {
            try SensorLinkAudioPreparation.prepare(
                repository: fixture.repository,
                output: fixture.output
            )
        }
        #expect(try Data(contentsOf: artifact) == Data("keep".utf8))
    }

    @Test
    func `builds each original package with its matching overlay`() throws {
        let output = URL(fileURLWithPath: "/tmp/sensorlink-output", isDirectory: true)
        let builds = SensorLinkAudioPreparation.buildSpecifications(output: output)

        #expect(builds.count == 7)
        #expect(
            builds[0].arguments == [
                "test", "-race", "-c", "-o", "/tmp/sensorlink-output/services.test",
                "./go/internal/agent/services",
            ]
        )
        #expect(builds[1].arguments[3] == "/tmp/sensorlink-output/pipewire-only.json")
        #expect(builds[2].arguments[3] == "/tmp/sensorlink-output/crossed-microphones.json")
        #expect(builds[3].arguments.last == "./go/internal/agent/mcusource")
        #expect(
            builds[4...6].allSatisfy {
                $0.arguments.last == "./go/internal/agent/mcusource"
                    && $0.arguments.contains("-overlay")
            }
        )
        #expect(builds[1...2].allSatisfy { $0.arguments.last == "./go/internal/agent/services" })
    }

    private struct Fixture {
        let temporaryRoot: URL
        let repository: URL
        let output: URL

        init() throws {
            temporaryRoot = FileManager.default.temporaryDirectory
                .appendingPathComponent("sensorlink-audio-preparation-\(UUID().uuidString)")
            repository = temporaryRoot.appendingPathComponent("repo", isDirectory: true)
            output = temporaryRoot.appendingPathComponent("output", isDirectory: true)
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
            try write(
                "before\nif src, ok := sensorLinkCaptureSource(deviceID); ok {\nsecond\nif src, ok := sensorLinkCaptureSource(deviceID); ok {\nreturn captureSource{alsaDevice: fmt.Sprintf(\"plughw:%d,%d,%d\", card, device, sub)}, true\n",
                to: "go/internal/agent/services/audio_service.go"
            )
            try write(
                "if connector, ok := tr.(interface{ Connect(context.Context) error }); ok {\n} else if aw := audioWriters[f.ChannelID]; aw != nil {\naw.WritePCM(f.Payload)\n",
                to: "go/internal/agent/mcusource/supervisor.go"
            )
        }

        func sourceURL(_ relative: String) -> URL {
            repository.appendingPathComponent(relative)
        }

        func sourceBytes() throws -> [Data] {
            try [
                Data(contentsOf: sourceURL("go/internal/agent/services/audio_service.go")),
                Data(contentsOf: sourceURL("go/internal/agent/mcusource/supervisor.go")),
            ]
        }

        func write(_ text: String, to relative: String) throws {
            let url = sourceURL(relative)
            try FileManager.default.createDirectory(
                at: url.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try text.write(to: url, atomically: true, encoding: .utf8)
        }

        func read(_ name: String, under directory: URL) throws -> String {
            try String(contentsOf: directory.appendingPathComponent(name), encoding: .utf8)
        }

        func overlay(_ name: String) throws -> [String: String] {
            let data = try Data(contentsOf: output.appendingPathComponent(name))
            let json = try #require(
                JSONSerialization.jsonObject(with: data) as? [String: [String: String]]
            )
            return try #require(json["Replace"])
        }

        func remove() {
            try? FileManager.default.removeItem(at: temporaryRoot)
        }
    }
}
