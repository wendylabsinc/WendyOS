# ``WendyKit``

Sign in to a Wendy account, select a device, and display its live cameras in SwiftUI.

## Overview

Start with one ``WendyClient`` per account screen. An ``Asset`` is an entry in
the account’s device list. Connecting gives you a ``Device`` that multiple views can share.
Call ``Device/apps()`` to list installed apps or ``WendyClient/refreshCameras()``
to load the camera list. Neither operation requires another sign-in.

### Show the selected device

Pass the session from the owning screen. SwiftUI observes the snapshot, so
connecting or disconnecting updates the view without a polling task.

```swift
import SwiftUI
import WendyKit

struct CameraWall: View {
    let session: WendyClient

    var body: some View {
        if let connection = session.snapshot.connection {
            ScrollView {
                LazyVStack {
                    ForEach(connection.cameras) { camera in
                        CameraView(device: connection.device, camera: camera)
                            .aspectRatio(16.0 / 9.0, contentMode: .fit)
                            .accessibilityLabel(camera.name)
                    }
                }
            }
        } else {
            Text("Choose a device")
        }
    }
}
```

Each ``CameraView`` owns its subscription. Removing one tile leaves the
others running. Give each tile its own ``CameraPlayback`` if you want to show
a stall indicator or control recovery. A picture can stall even as video
bytes continue to arrive.

### Restore an account and connect

Supply the deployment’s trusted ``Account/Settings`` and a stable slot for
this person. Let the person choose among the returned assets. A missing
saved login throws ``WendyClientError/signIn``. Offer interactive sign-in from
a user action. A connection failure calls for retrying the connection.

```swift
import WendyKit

@MainActor
func availableDevices(in session: WendyClient, settings: Account.Settings,
                      slot: String) async throws -> [Asset] {
    let store = try KeychainStore(settings: settings, slot: slot)
    try await session.authenticate(settings: settings, store: store) { account in
        try await account.restore()
    }
    try await session.refreshAssets(onlineOnly: true)
    return session.snapshot.assets ?? []
}

@MainActor
func select(_ asset: Asset, in session: WendyClient) async throws {
    session.disconnect()
    try await session.connect(to: asset)
    try await session.refreshCameras()
}
```

Use ``WendyClient/signOut()`` to forget the stored login.
Use ``WendyClient/close()`` when the owner goes away and you want to
restore the account next time. For multiple simultaneous device connections,
use ``Account`` directly and close each device when finished.

### Require hardware signing

For a new enrollment, choose a fresh credential slot and set
``Account/Identity/secureEnclave``. Use the same settings, slot and policy
when restoring on this device. Keep an existing software login in its own
slot until the new enrollment succeeds. Use only one writer per slot.

```swift
import WendyKit

func hardwareAccount(settings: Account.Settings, slot: String) async throws -> Account {
    let store = try KeychainStore(settings: settings, slot: slot)
    return try await Account(settings: settings, store: store, identity: .secureEnclave)
}
```

Call the account's sign-in method from a user action to enroll its public key.
Hardware signing requires Xcode 26 or later to build and compatible hardware
running macOS or iOS 26 or later. If
``WendyClientError/hardwareUnavailable`` occurs, keep the required policy and
explain the device requirement. Enrollment and restoration can also fail
when key access is unavailable.

The Secure Enclave signs without releasing the private key. The credential
record still holds session secrets and a device-bound key reference. Keep
the record private. Signing does not prompt for biometrics. Configure any
foreground unlock requirement separately. To require both protections, add
`identity: .secureEnclave` after `reason` in the unlock example below. Use a
fresh slot for that login.

### Require local authentication

Call this from an explicit foreground action. Use a localized reason and
include `NSFaceIDUsageDescription` on iOS. Here the device may accept its
passcode or password. Choose ``UnlockPolicy/biometryCurrentSet`` to require
the current biometric enrollment. Each policy starts with its own storage.

```swift
import AuthenticationServices
import SwiftUI
import WendyKit

@MainActor
func unlockCameras(session: WendyClient, settings: Account.Settings, slot: String,
                   redirect: URL, browser: WebAuthenticationSession) async throws {
    try await session.unlock(settings: settings, slot: slot, policy: .userPresence,
                             reason: "View your cameras") { account in
        do { return try await account.restore() }
        catch WendyClientError.signIn {
            return try await account.signIn(redirect: redirect, using: browser)
        }
    }
}
```

When iOS enters the background or macOS deactivates the app, the session
closes its streams and reports ``WendyClientError/locked``. Offer another unlock.
Dismissal throws `CancellationError`. For ``WendyClientError/invalidated``, ask
the person to set up a new protected slot. Avoid automatic retries or a
fallback to unprotected storage.

## Topics

### Account and device selection

- ``WendyClient``
- ``Account``
- ``Asset``
- ``Device``
- ``Camera``

### Playback and custom decoding

- ``CameraView``
- ``CameraPlayback``
- ``CameraPlayer``
- ``CameraStream``

### Credentials and errors

- ``UnlockPolicy``
- ``KeychainStore``
- ``CredentialStore``
- ``WendyClientError``
