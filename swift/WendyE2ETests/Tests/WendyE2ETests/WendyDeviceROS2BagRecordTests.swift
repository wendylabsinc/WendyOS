import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device ros2 bag record'` {
    /**
     Records a real camera publisher while an operator watches its changing exposure.
     Reopening the same camera shows a later phase. The downloaded bag contains
     those exact exposures, including their source stamps and lossless pixels.
     A second participant keeps exchanging heartbeats when the camera app is removed.
     */
    @Test(
        .enabled(
            if: ProcessInfo.processInfo.environment["WENDY_E2E_ROS2_PERCEPTION"] == "true"
                && ProcessInfo.processInfo.environment["WENDY_E2E_ROS2_DEVICE_BUS"] == "true"
        )
    )
    func `records the exposures seen on a ROS camera and retrieves the original images`()
        async throws
    {
        let fixture = ROS2Fixture(deviceBus: true)
        let app = fixture.app
        let script = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("Scripts/ROS2Perception/journey.py")
        let helper = "python3 -BI " + LocalCLIAssertions.quote(script.path) + " " + app
        let scenario = CLIAndAgentScenario(
            before: { cli, agent in
                try await fixture.prepare(cli, agent: agent)
                try await ROS2PerceptionProject.prepare(cli, app: app, recordingBag: true)
            },
            after: { cli, _ in
                var errors: [String] = []
                do { try await fixture.cleanUp(cli) } catch { errors.append("\(error)") }
                do {
                    let tool = try LocalCLIAssertions.quote(ROS2PerceptionProject.loopbackTool())
                    try await cli.sh("\(helper) restore \(tool)")
                } catch { errors.append("\(error)") }
                do {
                    let directory = try #require(cli.recorder?.testDirectoryPath)
                    let export = LocalCLIAssertions.quote(directory + "/perception")
                    try await cli.sh(
                        "if test -d \(app)/perception; then test ! -e \(export) && cp -R \(app)/perception \(export); fi"
                    )
                } catch { errors.append("\(error)") }
                try #require(errors.isEmpty, "\(errors)")
            }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.deployApp(cli)
            try await cli.sh("\(helper) start-peer")
            #if os(Linux)
                try await ROS2BagObserver(cli, app: app).record()
            #else
                throw CocoaError(.featureUnsupported)
            #endif
            let bag = fixture.command + " device ros2 bag"
            let camera = try ROS2CameraObserver(cli, app: app)
            let result = try await fixture.output(cli, "\(bag) list --json")
            struct Bag: Decodable {
                let name: String
                let sizeBytes, createdUnix: Int64
            }
            let entries = try JSONDecoder().decode([Bag].self, from: Data(result.utf8))
            let recorded = entries.filter { $0.name == app }
            try #require(
                recorded.count == 1 && recorded[0].sizeBytes > 0 && recorded[0].createdUnix > 0
            )
            try await cli.sh("\(bag) download \(app) \(app)/perception/download")
            try await camera.readDownloadedBag()
            let work = try #require(cli.workingDirectory)
            let directory = URL(fileURLWithPath: work).appendingPathComponent(app).appendingPathComponent("perception")
            try ROS2BagImages.verify(in: directory, camera: "p" + app.suffix(12))
            try await camera.observePeer(.beforeRemove)
            try await fixture.remove(cli)
            try await camera.observePeer(.departed)
        }
    }
}
