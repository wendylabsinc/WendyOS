# WendyCamera

Use the Swift package on iOS 18+ or macOS 15+. From the repository root, run
`SDK_OUTPUT=/absolute/path/to/WendyCamera bash sdk/swift/build.sh` with Xcode
and Go installed. Choose an empty output directory. Add that directory as a
local Swift package and link the WendyCamera product. The app needs no Go code.

## Sign in and choose a camera

In a SwiftUI view, declare `@Environment(\.webAuthenticationSession) private var browser`.
Use the settings for your deployment, a stable slot for each user, and the
registered HTTPS redirect for your app. Run the following from an async action.

```swift
let store = try KeychainStore(settings: settings, slot: "primary")
let account = try await Account(settings: settings, store: store)
let profile: Account.Profile
do {
    profile = try await account.restore()
} catch CameraError.signIn {
    profile = try await account.signIn(redirect: redirect, using: browser)
}
let devices = try await account.assets(onlineOnly: true)
```

Keep the account alive, surface any `profile.profileWarning`, and present the
devices in a picker. After selection, call `let device = try await account.connect(to: asset)`
and `let cameras = try await device.cameras()`. Keep the connected device in
view state. Both lists have stable IDs for SwiftUI.

```swift
CameraView(device: device, camera: camera)
```

For a device with exactly one eligible camera, use `CameraView(device: device)`.
The view opens a subscription, closes it when hidden or backgrounded, and
reopens it when visible. Use the optional failure callback for app-level
actions like signing back in. Close the device on disconnect. To sign out,
close all devices, call `try await account.signOut()` and then `account.close()`.
Closing alone keeps a stored session available for the next launch.

For custom controls use `CameraPlayback` and `CameraView(player: playback.player)`.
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
