import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2ReplayResultTests {
    private let digest = String(repeating: "a", count: 64)

    @Test
    func `accepts the exact successful recorded comparison`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.write(Self.successLog(digest: digest))

        try Go2ReplayResult.verify(
            name: "normal",
            exitCode: 0,
            log: fixture.log,
            manifestSHA256: digest,
            expectedError: nil
        )
    }

    @Test
    func `accepts an expected regression diagnostic only with the failing Go test`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.write(
            "--- FAIL: TestGo2H264KernelServiceAndContainerDelivery (0.01s)\n"
                + "Go2 writer kernel format is not H264 640x360\n"
        )

        try Go2ReplayResult.verify(
            name: "wrong-format",
            exitCode: 1,
            log: fixture.log,
            manifestSHA256: digest,
            expectedError: "Go2 writer kernel format is not H264 640x360"
        )
    }

    @Test
    func `rejects changed digest missing phase or unexpected extra evidence`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let wrongDigest = String(repeating: "b", count: 64)
        try fixture.write(Self.successLog(digest: wrongDigest))
        #expect(throws: (any Error).self) {
            try Go2ReplayResult.verify(
                name: "normal",
                exitCode: 0,
                log: fixture.log,
                manifestSHA256: digest,
                expectedError: nil
            )
        }

        try fixture.write(
            Self.successLog(digest: digest).replacingOccurrences(
                of: "GO2_RECORDED_CAPTURE_VERIFIED phase=1 frames=10 manifest=\(digest)\n",
                with: ""
            )
        )
        #expect(throws: (any Error).self) {
            try Go2ReplayResult.verify(
                name: "normal",
                exitCode: 0,
                log: fixture.log,
                manifestSHA256: digest,
                expectedError: nil
            )
        }
    }

    @Test
    func `rejects skips and mismatched expected failure status`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.write("--- SKIP: TestGo2H264KernelServiceAndContainerDelivery (0.00s)\n")
        #expect(throws: (any Error).self) {
            try Go2ReplayResult.verify(
                name: "normal",
                exitCode: 0,
                log: fixture.log,
                manifestSHA256: digest,
                expectedError: nil
            )
        }

        try fixture.write("unexpected output\n")
        #expect(throws: (any Error).self) {
            try Go2ReplayResult.verify(
                name: "wrong-format",
                exitCode: 0,
                log: fixture.log,
                manifestSHA256: digest,
                expectedError: "expected regression"
            )
        }
    }

    @Test
    func `refuses linked logs and invalid case metadata`() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.write(Self.successLog(digest: digest))
        let link = fixture.root.appendingPathComponent("linked.log")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: fixture.log)

        #expect(throws: (any Error).self) {
            try Go2ReplayResult.verify(
                name: "normal",
                exitCode: 0,
                log: link,
                manifestSHA256: digest,
                expectedError: nil
            )
        }
        #expect(throws: (any Error).self) {
            try Go2ReplayResult.verify(
                name: "../normal",
                exitCode: 0,
                log: fixture.log,
                manifestSHA256: digest,
                expectedError: nil
            )
        }
    }

    private static func successLog(digest: String) -> String {
        """
        --- PASS: TestGo2H264KernelServiceAndContainerDelivery (1.00s)
        GO2_RECORDED_CAPTURE_VERIFIED phase=0 frames=10 manifest=\(digest)
        GO2_RECORDED_CAPTURE_VERIFIED phase=1 frames=10 manifest=\(digest)
        GO2_RECORDED_CAPTURE_VERIFIED phase=0 frames=10 manifest=\(digest)
        GO2_RECORDED_KERNEL_CONTAINER_VERIFIED manifest=\(digest); image=sha256:example

        """
    }

    private struct Fixture {
        let root: URL
        let log: URL

        init() throws {
            root = FileManager.default.temporaryDirectory
                .appendingPathComponent("go2-replay-result-\(UUID().uuidString)", isDirectory: true)
            log = root.appendingPathComponent("result.log")
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
        }

        func write(_ text: String) throws {
            try Data(text.utf8).write(to: log)
        }

        func remove() {
            try? FileManager.default.removeItem(at: root)
        }
    }
}
