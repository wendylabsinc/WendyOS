import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2ReplayPreflightTests {
    @Test
    func `accepts only the complete ordinary-user Linux replay host`() throws {
        try Self.validate()

        #expect(Go2ReplayHostPreflight.requiredTools.count == 11)
        #expect(
            Go2ReplayHostPreflight.requiredElements == [
                "h264parse", "avdec_h264", "videoconvert", "fdsrc", "fdsink",
            ]
        )
    }

    @Test
    func `rejects another platform and root invocation before host checks`() throws {
        for (platform, uid) in [("macOS", 501), ("linux", 0)] {
            #expect(throws: (any Error).self) {
                try Go2ReplayHostPreflight.validateHost(platform: platform, effectiveUID: uid)
            }
        }
    }

    @Test
    func `names each missing host tool`() throws {
        for missing in Go2ReplayHostPreflight.requiredTools {
            let available = Set(Go2ReplayHostPreflight.requiredTools).subtracting([missing])
            #expect(throws: (any Error).self) {
                try Go2ReplayHostPreflight.validateTools(available)
            }
        }
    }

    @Test
    func `refuses an occupied camera node including a symlink`() throws {
        #expect(throws: (any Error).self) {
            try Self.validateMedia(videoNodePresent: true)
        }
    }

    @Test
    func `checks the reserved camera again immediately before each replay`() throws {
        #expect(throws: (any Error).self) {
            try Go2ReplayHostPreflight.validateCameraNode(
                true,
                message: "reserved camera was occupied before replay"
            )
        }
        try Go2ReplayHostPreflight.validateCameraNode(
            false,
            message: "reserved camera was occupied before replay"
        )
    }

    @Test
    func `requires the existing loopback character device and exact version`() throws {
        #expect(throws: (any Error).self) {
            try Self.validateMedia(loopbackControlIsCharacterDevice: false)
        }
        for version in ["0.15.3", "0.15.4\nextra", ""] {
            #expect(throws: (any Error).self) {
                try Self.validateMedia(loopbackVersion: version)
            }
        }
    }

    private static func validate(
        platform: String = "linux",
        effectiveUID: Int = 501,
        availableTools: Set<String> = Set(Go2ReplayHostPreflight.requiredTools),
        videoNodePresent: Bool = false,
        loopbackControlIsCharacterDevice: Bool = true,
        loopbackVersion: String = "0.15.4"
    ) throws {
        try Go2ReplayHostPreflight.validateHost(platform: platform, effectiveUID: effectiveUID)
        try Go2ReplayHostPreflight.validateTools(availableTools)
        try Go2ReplayHostPreflight.validateMedia(
            videoNodePresent: videoNodePresent,
            loopbackControlIsCharacterDevice: loopbackControlIsCharacterDevice,
            loopbackVersion: loopbackVersion
        )
    }

    private static func validateMedia(
        videoNodePresent: Bool = false,
        loopbackControlIsCharacterDevice: Bool = true,
        loopbackVersion: String = "0.15.4"
    ) throws {
        try Go2ReplayHostPreflight.validateMedia(
            videoNodePresent: videoNodePresent,
            loopbackControlIsCharacterDevice: loopbackControlIsCharacterDevice,
            loopbackVersion: loopbackVersion
        )
    }
}
