import AVKit
import SwiftUI
import WebKit
import WendyHost
import XCTest

@testable import WendyDesktop

final class InstallTests: XCTestCase {
    func testRecoveryAndMediaRoutesStaySeparate() {
        let recovery = InstallGuide(board: .orinNano, method: .recoveryNVMe)
        XCTAssertFalse(recovery.method.isMedia)
        XCTAssertNil(
            recovery.preparationVideo,
            "Recovery must not show an external NVMe enclosure video"
        )
        let rootfs = InstallGuide(board: .orinNano, method: .rootfsNVMe)
        XCTAssertTrue(rootfs.method.rootfsOnly)
        XCTAssertEqual(rootfs.preparationVideo, "jetson-nvme-mac-adapter")
        XCTAssertTrue(rootfs.eraseScope.contains("unchanged"))
        XCTAssertFalse(InstallBoard.agxOrin.methods.contains(.rootfsSD))
        XCTAssertFalse(InstallBoard.orinNano.methods.contains(.recoveryEMMC))
        XCTAssertEqual(InstallBoard.lite.methods, [.serial])
    }

    @MainActor func testInstallerRequiresReviewedTarget() async throws {
        let session = InstallSession()
        session.select(.lite)
        XCTAssertTrue(session.needsTarget)
        XCTAssertTrue(session.target.isEmpty)
        session.confirmation = "ERASE"
        session.start()
        XCTAssertFalse(session.running)
        session.password = "test"
        session.answers["board"] = "example"
        session.select(.pi5)
        XCTAssertEqual(session.method, .sd)
        XCTAssertTrue(session.password.isEmpty)
        XCTAssertTrue(session.answers.isEmpty)
        XCTAssertTrue(session.confirmation.isEmpty)
        session.step = .configure
        session.acceptOpenAccess = true
        do {
            try await session.next()
            XCTFail("Missing target must block review")
        } catch {
            XCTAssertNil(session.plan)
            XCTAssertFalse(session.running)
        }
        XCTAssertTrue(
            HardwareInstaller.agentCommand(linux: true).contains("--network-access network")
        )
        XCTAssertFalse(HardwareInstaller.agentCommand(linux: false).contains("--network-access"))
    }
    @MainActor func testRecoveryRequiresExplicitOpenAccess() async throws {
        let session = InstallSession()
        session.select(.orinNano)
        session.method = .recoveryNVMe
        session.step = .configure
        session.ssid = "Example"
        session.password = "test-value"
        XCTAssertFalse(session.accessReady)
        do {
            _ = try await HardwareInstaller.review(session.request)
            XCTFail("Expected a missing device access error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("Unsecured / Open"))
        }
        session.acceptOpenAccess = true
        XCTAssertTrue(session.request.acceptOpenAccess)
        XCTAssertTrue(session.accessReady)
        session.backFromSettings()
        XCTAssertFalse(session.request.acceptOpenAccess)
        session.select(.lite)
        XCTAssertTrue(session.accessReady)
    }

    @MainActor func testInstallerRequiresExplicitOpenNetwork() async throws {
        let session = InstallSession()
        session.select(.lite)
        session.step = .configure
        XCTAssertTrue(session.wifiReady)
        session.ssid = "Example"
        XCTAssertFalse(session.wifiReady)
        XCTAssertFalse(session.request.openNetwork)
        do {
            _ = try await HardwareInstaller.review(session.request)
            XCTFail("Expected a missing password error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("Wi-Fi password"))
        }
        session.password = "test-value"
        XCTAssertTrue(session.wifiReady)
        XCTAssertEqual(session.request.password, "test-value")
        XCTAssertFalse(session.wifiSummary.contains("test-value"))
        session.openNetwork = true
        XCTAssertTrue(session.password.isEmpty)
        XCTAssertTrue(session.request.openNetwork)
        XCTAssertTrue(session.wifiReady)
        session.openNetwork = false
        XCTAssertFalse(session.wifiReady)
        session.openNetwork = true
        session.ssid = "Another"
        XCTAssertFalse(session.openNetwork)
        XCTAssertFalse(session.wifiReady)
        session.password = "test-value"
        session.ssid = ""
        XCTAssertTrue(session.password.isEmpty)
        XCTAssertTrue(session.wifiReady)
        XCTAssertEqual(session.wifiSummary, "Skip")
    }

    func testPhysicalGuidesAndBundledMedia() {
        for board in InstallBoard.allCases {
            for method in board.methods {
                let guide = InstallGuide(board: board, method: method)
                XCTAssertFalse(guide.preparation.isEmpty)
                XCTAssertFalse(guide.afterInstall.isEmpty)
                for name in [guide.preparationVideo, guide.bootVideo].compactMap({ $0 }) {
                    XCTAssertNotNil(
                        Bundle.main.url(
                            forResource: name,
                            withExtension: "mp4",
                            subdirectory: "installation"
                        ),
                        name
                    )
                }
            }
        }
        let sd = InstallGuide(board: .pi5, method: .sd)
        let nvme = InstallGuide(board: .pi5, method: .nvme)
        XCTAssertNotEqual(sd.preparationVideo, nvme.preparationVideo)
        XCTAssertTrue(nvme.afterInstall.joined().contains("M.2 HAT"))
        let dragon = InstallGuide(board: .iq8275, method: .edl)
        XCTAssertTrue(dragon.preparation.joined().contains("Move only switch 3"))
        XCTAssertEqual(dragon.edlSwitchNumber, "3")
        XCTAssertTrue(dragon.afterInstall.joined().contains("OFF"))
        let nano = InstallGuide(board: .orinNano, method: .recoveryNVMe)
        XCTAssertTrue(nano.preparation.joined().contains("pin 9 (GND) and pin 10 (FC REC)"))
    }
    func testOrangePiInstallsADiskImageFromMicroSD() {
        XCTAssertEqual(InstallBoard.orangePi5Pro.methods, [.sd])
        let guide = InstallGuide(board: .orangePi5Pro, method: .sd)
        XCTAssertNil(guide.bootVideo, "the boot video shows a Raspberry Pi")
        XCTAssertEqual(
            guide.documentation.absoluteString,
            "https://docs.wendy.dev/latest/installation/wendyos-orange-pi-5-pro"
        )
    }
    @MainActor func testBundled3DGuidesLoadOfflineInWebKit() async throws {
        for board in ["jetson-orin-nano", "dragonwing-iq-9075", "raspberry-pi-5"] {
            let config = WKWebViewConfiguration()
            let root = try XCTUnwrap(Bundle.main.resourceURL?.appendingPathComponent("Install3D"))
            config.setURLSchemeHandler(
                InstallAssetScheme(root: root),
                forURLScheme: "wendy-install"
            )
            let web = WKWebView(
                frame: NSRect(x: 0, y: 0, width: 900, height: 490),
                configuration: config
            )
            let window = NSWindow(
                contentRect: web.frame,
                styleMask: [.titled],
                backing: .buffered,
                defer: false
            )
            window.contentView = web
            window.orderFront(nil)
            defer {
                window.orderOut(nil)
                window.contentView = nil
                web.stopLoading()
            }
            web.load(
                URLRequest(url: URL(string: "wendy-install://bundle/index.html?board=\(board)")!)
            )
            var ready = false
            var failure: String?
            for _ in 0..<150 {
                ready =
                    (try? await web.evaluateJavaScript("window.guideReady === true")) as? Bool
                    == true
                failure =
                    (try? await web.evaluateJavaScript("window.guideError || null")) as? String
                if ready || failure != nil { break }
                try await Task.sleep(for: .milliseconds(200))
            }
            XCTAssertTrue(ready, "\(board): \(failure ?? "3D guide timed out")")
            if ready {
                let step = board == "jetson-orin-nano" ? 2 : (board == "dragonwing-iq-9075" ? 1 : 0)
                _ = try await web.evaluateJavaScript("window.installGuide.select(\(step))")
                let screenshot = try await web.takeSnapshot(configuration: nil)
                let attachment = XCTAttachment(image: screenshot)
                attachment.name = "3D setup \(board)"
                attachment.lifetime = .keepAlways
                add(attachment)
            }
        }
    }

    @MainActor func testThorGuideMountsNativeVideoPlayer() async throws {
        let guide = InstallGuidanceView(guide: InstallGuide(board: .thor, method: .thorRecovery))
        let host = NSHostingView(rootView: guide.frame(width: 700, height: 600))
        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 700, height: 600),
            styleMask: [.titled],
            backing: .buffered,
            defer: false
        )
        window.contentView = host
        window.orderFront(nil)
        defer {
            window.orderOut(nil)
            window.contentView = nil
        }
        try await Task.sleep(for: .milliseconds(500))
        host.layoutSubtreeIfNeeded()
        func players(_ view: NSView) -> [AVPlayerView] {
            (view as? AVPlayerView).map { [$0] } ?? view.subviews.flatMap(players)
        }
        let video = try XCTUnwrap(players(host).first)
        XCTAssertNotNil(video.player?.currentItem)
    }

    @MainActor func testNativeVerificationDoesNotNeedInstallerOrModifyInstallState() async {
        let session = InstallSession()
        session.address = " device.invalid "
        XCTAssertNil(session.bootRequest)
        session.version = " 1.0 "
        session.requireEnrollment = true
        await session.verify { request in
            XCTAssertEqual(request.address, "device.invalid")
            XCTAssertEqual(request.deviceType, "raspberry-pi-5")
            XCTAssertEqual(request.version, "1.0")
            XCTAssertTrue(request.requireEnrollment)
            XCTAssertTrue(session.verifying)
        }
        XCTAssertTrue(session.verified)
        XCTAssertFalse(session.running)
        XCTAssertFalse(session.installed)
        session.address = "different.invalid"
        XCTAssertFalse(session.verified)
        await session.verify { _ in session.requireEnrollment = false }
        XCTAssertFalse(session.verified)
        session.select(.other)
        session.address = "different.invalid"
        session.installed = true
        await session.verify { request in
            XCTAssertNil(request.deviceType)
            XCTAssertNil(request.version)
            throw WendyError(message: "Enrollment unverified")
        }
        XCTAssertFalse(session.verified)
        XCTAssertEqual(session.verificationError, "Enrollment unverified")
        XCTAssertTrue(session.installed)
    }

    @MainActor func testNativeVerificationRejectsInvalidAddressThroughHostBridge() async {
        let session = InstallSession()
        session.select(.other)
        session.address = "invalid address"
        await session.verify()
        XCTAssertFalse(session.verified)
        XCTAssertTrue(session.verificationError?.contains("invalid device address") == true)
    }

    @MainActor func testGuidanceRendersAtSidebarWidth() throws {
        let content = VStack(spacing: 20) {
            OrinRecoveryDiagram()
            DragonwingSwitchDiagram()
            DragonwingSwitchDiagram(boot: true)
            MediaInstallDiagram(sd: true)
            MediaInstallDiagram(sd: false)
        }.padding(24).frame(width: 660).background(Color(nsColor: .windowBackgroundColor))
        let renderer = ImageRenderer(content: content)
        renderer.scale = 2
        let image = try XCTUnwrap(renderer.nsImage)
        let attachment = XCTAttachment(image: image)
        attachment.name = "Installation guidance"
        attachment.lifetime = .keepAlways
        add(attachment)
        // A local artifact also makes the hardware diagrams easy to inspect.
        let data = try XCTUnwrap(image.tiffRepresentation)
        let bitmap = try XCTUnwrap(NSBitmapImageRep(data: data))
        try bitmap.representation(using: .png, properties: [:])?.write(
            to: URL(fileURLWithPath: NSTemporaryDirectory()).appendingPathComponent(
                "wendy-install-guidance.png"
            )
        )
    }
}
