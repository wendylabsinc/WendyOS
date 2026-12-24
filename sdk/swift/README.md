# Wendy SDK for Apple platforms

Display live H.264 video from an enrolled Wendy device in SwiftUI. The
package includes device discovery within your account, browser sign-in,
Keychain storage and a player. Requires Swift 6 with iOS 18+ or macOS 15+.

In Xcode, choose **File → Add Package Dependencies**. Choose **Add Local** and select
the staged `WendyKit` directory. Link the **WendyKit** product to your
app target. You can now import a single module.

## Display a camera

Pass a connected device and one of its cameras to a view. Keep the device
alive for the lifetime of the screen. The view owns its video subscription.

```swift
import SwiftUI
import WendyKit

struct LiveFeed: View {
    let device: Device
    let camera: Camera

    var body: some View {
        CameraView(device: device, camera: camera)
            .aspectRatio(16.0 / 9.0, contentMode: .fit)
            .accessibilityLabel(camera.name)
    }
}
```

The screen needs network access to the gateway. Viewing a remote camera
doesn't require access to the phone's camera.

## Sign in and choose a camera

Import `AuthenticationServices` for browser sign-in.
Keep one session in the SwiftUI scope that owns the account. A session manages
one selected device. Multiple views can share it, each with an independent
camera subscription.

```swift
@State private var session = WendyClient()
@Environment(\.webAuthenticationSession) private var browser
```

Use your deployment settings, a stable Keychain slot for each user, and the
registered HTTPS redirect. Run this from an async action where the user
expects to sign in. For silent restore, omit the browser fallback.

```swift
let store = try KeychainStore(settings: settings, slot: "primary")
try await session.authenticate(settings: settings, store: store) { account in
    do { return try await account.restore() }
    catch WendyClientError.signIn {
        return try await account.signIn(redirect: redirect, using: browser)
    }
}
try await session.refreshAssets(onlineOnly: true)
```

For a protected login, call `session.unlock(settings: settings, slot: "primary",
policy: .userPresence, reason: "View your cameras")` from a foreground button.
Pass the same restore and sign-in closure as above. Use `.biometryCurrentSet`
to require the current biometric enrollment. Each policy uses a separate slot
and leaves earlier logins untouched. On iOS include `NSFaceIDUsageDescription`.
The session locks on iOS background entry or macOS deactivation. See
`WendyClient.unlock` in Xcode for recovery options.

For a new hardware-backed login, pass `identity: .secureEnclave` to
`Account`, `session.authenticate` or `session.unlock`. Use a fresh slot and
the same identity policy on restore. This requires Xcode 26 or later and
a compatible device running iOS 26+ or macOS 26+. Unsupported builds and
devices throw `WendyClientError.hardwareUnavailable` without a software fallback.
Protect the saved login even when the device holds the signing key.

Present `session.snapshot.assets` in a picker. When switching devices, call `session.disconnect()` first. After selection call
`try await session.connect(to: asset)`, then `try await session.refreshCameras()`.
Render the cameras by stable ID.

```swift
if let connection = session.snapshot.connection {
    ForEach(connection.cameras) { camera in
        CameraView(device: connection.device, camera: camera)
    }
}
```

SwiftUI observes `session.snapshot` directly. UIKit can subscribe to
`session.publisher` on the main actor to receive the current snapshot and
subsequent updates. Cancelling a subscription only stops observation.
The snapshot includes the active operation, typed error, profile and any
`profileWarning`. Previous inventory stays visible during refresh. Call
`refreshAssets()` and `refreshCameras()` when new results are needed.

Use `session.cancel()` to interrupt a pending request or cancel its Swift
task. Await completion before retrying. Call `session.disconnect()` to leave
the device while retaining the account. Call `try await session.signOut()`
to clear credentials, or `session.close()` to tear down the session while
keeping stored credentials. Replacing an account clears its inventory and
closes its streams before starting the new login.

For several devices use `Account` directly and keep each returned `Device`
alive until its viewers close. On a device with one eligible camera, use
`CameraView(device: device)`. The view opens a subscription, closes it when
hidden or backgrounded, and reopens it when visible. Its optional failure
callback can prompt the app to request sign-in again.

To observe a managed camera, keep a `@State private var playback = CameraPlayback()`
and pass it to `CameraView(device: device, camera: camera, playback: playback)`.
Read `playback.state` from SwiftUI. Each visible camera needs its own controller.
The player reports `.playing` after a renderer has a picture. If presentation
stops advancing for five seconds it reports `.stalled` and keeps reading.
To reopen automatically, use `CameraPlayback(restartOnStall: true)`. This
enters `.recovering` during the retry. A second timeout without a picture
reports `.failed(.stalled)` and offers a manual retry. Increase the interval with
`CameraPlayback(stallTimeout: .seconds(15))` for low-rate cameras.

For custom controls use `CameraView(player: playback.player)` and call
`await playback.play(device: device, cameraID: camera.id)` in a view-owned task.
The player monitors attached surfaces only. Detaching the last surface suspends
presentation checks. Cancel the task or call `playback.stop()` to end the stream.
To process the H.264 stream directly, call `let stream = try await device.open(camera)`,
use `defer { stream.close() }` and read with `for try await chunk in stream`.
Each subscription has one reader. Cancelling a pending read closes that subscription.

## Handle failures

| Result | What your app can offer |
| --- | --- |
| `.signIn` | Show a sign-in action for the account. |
| `.cameraCredentials` | Ask the operator to check access to that camera. |
| `.disconnected` | Reconnect the device and retain the account. |
| `.restart` | Open a new subscription on the device. |
| `.storage` | Check access to the saved login and retry without clearing it. |
| `.ambiguous` or `.missing` | Refresh the camera list and choose a stable ID. |

## Run the example from the source checkout

To build the package from source, run
`SDK_OUTPUT=/absolute/path/to/WendyKit bash sdk/swift/build.sh` from the
repository root with Xcode, Go, CMake, Ninja and an unused destination.
From `sdk/swift`, copy `Examples/Viewer` beside the generated WendyKit package and run
`xcodegen generate` inside Viewer. Open Orchard.xcodeproj, choose Orchard
or OrchardMac, and configure signing. The example accepts an exported login.
Treat the file as a credential and keep it outside the app bundle.

For browser sign-in, register the exact HTTPS `/auth/callback` URL for your
public OAuth client. Enable Associated Domains for your signed app ID and
list that ID under `webcredentials.apps` in the host's Apple app association.
In Viewer, copy `Deployment.example.json` to `Sources/Viewer/Deployment.json`
and replace the sample values with your trusted deployment settings. Run
`bash generate.sh` after changing the callback to generate the entitlement
for both targets. Never bundle tokens or private credentials.

Run `bash sdk/swift/test.sh` for offline contract tests. Set `SIMULATOR_UDID`
to include an iOS simulator. These builds use a local video fixture and are
isolated from the package for real devices.

## Apple binary package

Run `bash sdk/swift/Companion/build.sh /path/to/WendyKit` in a clean
checkout with Xcode, Go, CMake and Ninja. Copy the resulting folder to the
consumer, verify `shasum -a 256 -c SHA256SUMS` inside it and add it as a local
Swift package in Xcode. It supports arm64 devices and simulators on iOS 18+ and Apple silicon Macs on macOS 15+.
`REVISION` identifies the source commit. Rebuild the whole package when updating.

Import `WendyKit` for accounts, device services, video decoding and streaming.
After `try await session.connect(to: asset)`, use the connected device's
`apps()`, `startApp(_:)`, `stopApp(_:)` and `cameras()` without another login.
A `DiscoveredDevice` describes a sighting. A `Device` owns an authenticated connection.
On iOS, add `WendyUI` for prebuilt SwiftUI screens or `WendySites` for 3D
scenes and calibration. Only the sites product links the vision libraries. These products share one native runtime. Camera sessions
and the companion manage their own sign-in state. For the companion,
set `WendyProfileAccessGroup` in Info.plist to an entitled App Group. Supply
the privacy descriptions for the features you enable, including Bluetooth and
local network discovery. Own one model and appearance store per app. If you use
the companion without its views, call `try await HostSession.shared.initializeMobile()`
instead of starting the model.

```swift
import SwiftUI
import WendyUI

struct Devices: View {
    @StateObject private var model = AppModel()
    @StateObject private var appearances = DeviceAppearanceStore()

    var body: some View {
        NavigationStack { NearbySetupButton() }
            .modifier(NearbySetupPrompt())
            .environmentObject(model)
            .environmentObject(appearances)
            .task { await model.start() }
            .task { await model.cleanup.run() }
            .task(id: model.initialized) { await model.observeEvents() }
    }
}
```

For VPN, link `WendyVPN` only in a packet tunnel extension with the same
App Group and `WendyProfileAccessGroup`. Set its principal class to a stateless
`final class PacketTunnelProvider: WendyPacketTunnelProvider, @unchecked Sendable {}`.
Use the app identifier plus `.NetProxy` or set `WendyTunnelProviderIdentifier`
in the app. Enable Network Extensions on both targets. Present
`MobileVPNView(model: model)` and observe status in a scene task with
`await model.vpn.observeStatus()`.

## Host sessions

`HostSession.shared` owns the main connection. For a wall of independent
previews, create a fresh `PreviewSession` for each stream. Call
`cameras(selector:requiresMTLS:)` with the selected device's transport policy,
pass a stable ID to `play(_:)`, then use `for try await event in preview.events`.
Each session supports one reader. Cancel the consuming task and await
`preview.close()` when leaving the view. The main session stays connected.
Use `HostSession.shared.events` for app-wide account, logging and device events.

`WendyKit` includes pure Swift playback. Its `CameraSurface` and
`VideoDecoder` support custom playback and calibration without choosing
a transport. The camera product uses the same decoder.
