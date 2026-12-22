# WendyCamera

Use the Swift package on iOS 18+ or macOS 15+. From the repository root, run
`SDK_OUTPUT=/absolute/path/to/WendyCamera bash sdk/swift/build.sh` with Xcode
and Go installed. Choose an empty output directory. Add that directory as a
local Swift package and link the WendyCamera product. The app needs no Go code.

## Sign in and choose a camera

Keep one session in the SwiftUI scope that owns the account. A session manages
one selected device. Multiple views can share it, each with an independent
camera subscription.

```swift
@State private var session = CameraSession()
@Environment(\.webAuthenticationSession) private var browser
```

Use your deployment settings, a stable Keychain slot for each user, and the
registered HTTPS redirect. Run this from an async action where the user
expects to sign in. For silent restore, omit the browser fallback.

```swift
let store = try KeychainStore(settings: settings, slot: "primary")
try await session.authenticate(settings: settings, store: store) { account in
    do { return try await account.restore() }
    catch CameraError.signIn {
        return try await account.signIn(redirect: redirect, using: browser)
    }
}
try await session.refreshAssets(onlineOnly: true)
```

Present `session.snapshot.assets` in a picker. After selection call
`try await session.connect(to: asset)` and render the cameras by stable ID.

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

## Run the example

Copy `Examples/Viewer` beside the generated WendyCamera package and run
`xcodegen generate` inside Viewer. Open Orchard.xcodeproj, choose Orchard
or OrchardMac, and configure signing. The example accepts an exported login.
Treat the file as a credential and keep it outside the app bundle.

For browser sign-in, enable Associated Domains for the callback host, configure
its Apple app association, register the app's HTTPS `/auth/callback` redirect,
and include a trusted Deployment.json resource in the app target. It contains
`redirect` and a nested `settings` object with `auth_base`, `client_id`,
`identity_resource`, `identity_endpoint`, `cloud_resource`, `cloud_grpc` and
`relay_issuer`. Never bundle tokens or private credentials.

Run `bash sdk/swift/test.sh` for offline contract tests. Set `SIMULATOR_UDID`
to include an iOS simulator. These builds use a local video fixture and are
isolated from the package for real devices.
