import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy data campaign deploy'` {
    let scenario = CLIAndAgentScenario()

    /**
     A camera source's `capture.store` decides what an episode keeps of its
     continuous recording: `video` (the default) keeps the video, `frames`
     keeps the camera's whole frames, and `both` keeps the two. A triggered
     campaign seals an episode holding the matching files for each value.
     */
    @Test(
        .disabled(
            "DEVICE: episode files per 'capture.store' value need a WendyOS device with a camera attached; no host-only fixture."
        )
    )
    func `keeps the episode files that a camera 'capture.store' states`() async throws {
        // TODO: enable with a device-bound camera fixture.
    }
}
