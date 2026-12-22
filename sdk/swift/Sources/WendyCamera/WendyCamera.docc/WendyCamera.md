# ``WendyCamera``

Sign in to a Wendy account, select a device, and display its live cameras in SwiftUI.

## Overview

Start with one ``CameraSession`` per account screen. An ``Asset`` is an entry in
the account’s device list. Connecting to one gives you a ``Device`` and a list
of cameras. You can share that device across multiple views.

### Show the selected device

Pass the session from the owning screen. SwiftUI observes the snapshot, so
connecting or disconnecting updates the view without a polling task.

```swift
import SwiftUI
import WendyCamera

struct CameraWall: View {
    let session: CameraSession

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
saved login throws ``CameraError/signIn``. Offer interactive sign-in from
a user action. A connection failure calls for retrying the connection.

```swift
import WendyCamera

@MainActor
func availableDevices(in session: CameraSession, settings: Account.Settings,
                      slot: String) async throws -> [Asset] {
    let store = try KeychainStore(settings: settings, slot: slot)
    try await session.authenticate(settings: settings, store: store) { account in
        try await account.restore()
    }
    try await session.refreshAssets(onlineOnly: true)
    return session.snapshot.assets ?? []
}

@MainActor
func select(_ asset: Asset, in session: CameraSession) async throws {
    session.disconnect()
    try await session.connect(to: asset)
}
```

Use ``CameraSession/signOut()`` to forget the stored login.
Use ``CameraSession/close()`` when the owner goes away and you want to
restore the account next time. For multiple simultaneous device connections,
use ``Account`` directly and close each device when finished.

## Topics

### Account and device selection

- ``CameraSession``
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

- ``KeychainStore``
- ``CredentialStore``
- ``CameraError``
