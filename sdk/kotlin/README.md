# WendyKit for Android

Display live H.264 video in Compose. The SDK manages subscriptions, decodes
video and reports playback state. It also exposes a cold Flow for custom
decoders. Supports Android 9 (API 28) and later on arm64-v8a and x86_64.

## Add the dependency

Configure the [staged Maven repository](../README.md#kotlin) in
`settings.gradle.kts`. In your Compose app module, add the camera artifact.
Gradle resolves its transitive dependencies. Replace the local preview version with the version you staged.

```kotlin
dependencies {
    implementation("dev.wendy:wendy-kit:0.1.0-local")
}
```

## Display a camera

Once the user has selected a camera, pass the device and camera together.
Keep the device in a screen owner such as a ViewModel. Compose owns the
subscription while the surface is visible and the lifecycle is started.

```kotlin
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import dev.wendy.kit.Camera
import dev.wendy.kit.CameraView
import dev.wendy.kit.Device
import dev.wendy.kit.Failure

@Composable
fun LiveFeed(
    device: Device,
    camera: Camera,
    onFailure: (Failure) -> Unit,
    modifier: Modifier = Modifier,
) {
    CameraView(device, camera, modifier, onFailure = onFailure)
}
```

The SDK declares internet access in its manifest. A remote viewer doesn't
need permission to use the phone's camera.

## Try the example

Use `-PwendyVersion=VERSION` on both the publication and Orchard builds to
select a different version.

[Orchard](examples/Orchard) also shows how to consume a release AAR directly.
In that case the app declares the library's dependencies itself. Use
`bash check.sh /absolute/path/to/a/new/directory` to build the independent
release viewer and a separate debug viewer with offline contract tests.
Only the debug library includes the local test server.

## Sign in and select a camera

Import `dev.wendy.kit.*`. Create an account from trusted deployment settings. Keep one owner per user
slot, for example in a ViewModel. A persistent account uses Android Keystore
and stores the encrypted session outside app backups. For an existing app
vault, implement [CredentialStore](src/main/java/dev/wendy/kit/CredentialStore.kt)
and use `WendyClient(settings, store = vault)`. Unlock it in the foreground before
calling the SDK because renewal can access storage on a worker thread.

```kotlin
val account = WendyClient.persistent(context, settings, slot = "primary")
val profile = account.restore()
val assets = account.assets(onlineOnly = true)
```

Handle `WendyException` by its `reason`. For `Failure.SIGN_IN`, open the
URL from `account.begin(email, redirect)` in the browser and pass the verified
HTTPS app link to `account.complete(callback)`. Keep the same account during
the round trip and cancel the attempt on dismissal. See
[the browser example](examples/Orchard/src/main/java/example/orchard/BrowserLogin.kt).
Show any profile warning. Let the user retry a disconnected session without
asking them to sign in again.

## Require a foreground unlock

On Android 11+, keep a `ProtectedAccount(settings, "primary", UnlockPolicy.USER_PRESENCE)`
in your ViewModel and call `owner.unlock(activity, "Unlock cameras")` from a
button action. The returned account can restore its login. Use
`UnlockPolicy.CURRENT_BIOMETRICS` for strong biometrics tied to enrollment
without device credential fallback. Each policy has its own slot.

For browser login start with `owner.begin(email, redirect)`, then unlock after
returning and pass the verified callback to `account.complete(callback)`.
Observe `owner.state` to hide content when the activity stops or the five-minute
default lifetime expires. Locking closes the account and devices. Handle
`UnlockException.reason` separately from service errors. Renewal never opens UI.

## Observe a device or camera picker

For a picker, create a shared inventory once in a ViewModel. Expose the
read-only account state to the screen. A successful restore or browser
login publishes `AccountState.SignedIn(profile)`. Signing out removes
the profile and invalidates the device list. See the [Orchard sign-in
configuration](examples/Orchard/README.md) to enable browser sign-in.

```kotlin
val session = account.session
val devices = account.observeAssets(viewModelScope, onlineOnly = true)
```

Collect the state with the screen lifecycle. The first active collector
fetches the inventory, and leaving the last screen cancels the request.
The next observer fetches fresh data. A user can refresh at any time.

```kotlin
val state by model.devices.state.collectAsStateWithLifecycle()
when (val inventory = state) {
    InventoryState.Inactive -> Unit
    InventoryState.Loading -> LinearProgressIndicator()
    is InventoryState.Ready -> DevicePicker(inventory.items)
    is InventoryState.Failed -> RetryButton(onClick = model.devices::refresh)
}
```

Once the user picks an asset, call `account.connect(asset)` from a
coroutine. Keep the device in the screen's state. Use
`device.observeCameras(scope)` for the same lifecycle-aware behavior, or
`device.cameras()` for a single lookup. Cancel the scope when the owner
is destroyed. For the selected camera, display the following in a composable.

```kotlin
val state = rememberCameraViewState()
val playback by state.playback.collectAsStateWithLifecycle()
CameraView(device, camera, Modifier.fillMaxWidth().aspectRatio(16f / 9f), state = state) {
    showFailure(it)
}
if (playback.phase == PlaybackPhase.STALLED) Text("Waiting for fresh video")
```

Each view owns a subscription while its surface is available and the screen
is started. Only a presented frame earns `PLAYING`. After three seconds
without a fresh picture the view reports `STALLED`. Pass `reconnectOnStall = true`
to reopen the stream after fifteen seconds without decoder output. Use `device.video(camera)`
for an ordered Flow of Annex B chunks. Each collector opens a subscription.
A chunk can contain only part of a picture. Keep all chunks in order and
avoid `conflate` or `collectLatest` when feeding a decoder.
Close the device when leaving the session. Call `account.signOut()` to forget
saved credentials. Calling `account.close()` alone preserves the saved login.

## Handle failures

| Failure | What your app can offer |
| --- | --- |
| `SIGN_IN` | Offer browser sign-in for the account. |
| `CAMERA_CREDENTIALS` | Ask the operator to check access to the camera. |
| `DISCONNECTED` | Reconnect the device and retain the account. |
| `RESTART` | Open a new subscription on the device. |
| `STORAGE` | Retry access to the saved login without clearing it. |
| `AMBIGUOUS` or `MISSING` | Refresh the list and let the user choose a camera. |

Let coroutine cancellation propagate when a screen closes. Catch
`WendyException` where the screen can offer a recovery action.

## Apps with an existing Wendy runtime

An app already linked to the full Go mobile backend can use the
[platform](platform) and [player](player) modules with its existing connection.
Pass its suspending call adapter to `PreviewTransport` and use `withPreview`
to scope reads and cancellation. Observe `CameraPlayer.playback` for display
health or use `onFrameRendered` for individual presentation timestamps.
Link only one Go runtime per process.

Use `HostMedia(transport, context.cacheDir)` for inbox notifications, gallery
metadata and recording playback. Delete downloaded video and audio files
when the viewer or exporter has finished with them.

## Full Android clients

Run `sdk/kotlin/host/stage.sh 0.1.0-local` in the producer checkout with JDK 17+,
Android SDK 36 and NDK r29. Unzip `apps/android/build/wendy-android-0.1.0-local.zip`
on the client and run `shasum -a 256 -c SHA256SUMS` inside it. Point
`WENDY_ANDROID_SDK` at that directory. [Connections](examples/Connections)
shows the Maven repository, permissions and launcher configuration.

Use `dev.wendy:wendy-kit:0.1.0-local` for device services. Add
`wendy-ui` for Compose, `wendy-vpn` for VPN settings and service registration,
and `wendy-sites` for 3D scenes. These modules share one native runtime.
The optional packages are `dev.wendy.ui`, `dev.wendy.vpn` and `dev.wendy.sites`.
VPN requires API 29.

A `WendyClient` owns one account. Use `client.connect(asset).use { device -> … }`
to scope a connection. List installed apps with `device.apps()`, pass an app to
`device.startApp(app)` or `device.stopApp(app)`, and list cameras with
`device.cameras()`. All four calls use the same device connection. A
`DiscoveredDevice` is a discovery result, not an open connection.

Register `dev.wendy.kit.WendyApplication` or a subclass. In Compose,
wrap the activity content once in `WendySession`. Supply your own theme
and navigation, forward browser requests with `model.openLink`, and route
`WendyVpnService.OPEN` to `VpnScreen` if enabled. Review the merged manifest
and foreground service declarations before distribution.
