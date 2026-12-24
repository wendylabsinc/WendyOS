# wendy.json Reference

The `wendy.json` file configures your WendyOS application's identity and entitlements (permissions).

## File Structure

```json
{
  "appId": "com.example.myapp",
  "version": "1.0.0",
  "platform": "linux",
  "entitlements": [
    { "type": "network", "mode": "host" }
  ]
}
```

| Field | Description |
|-------|-------------|
| `appId` | Unique identifier (reverse domain notation recommended) |
| `version` | Application version string |
| `platform` | Target platform: `linux`, `wendyos`, `wendy-lite`, or `darwin` |
| `brewfile` | Optional relative Brewfile path for native Darwin deployments; project-root `Brewfile.wendy` is auto-detected |
| `entitlements` | Array of entitlement objects specifying required permissions |

## Platforms

| Value | Description |
|-------|-------------|
| `linux` | Linux edge device; the device architecture is inferred |
| `wendyos` | Compatibility alias for `linux`; apps run in containers |
| `wendy-lite` | ESP32 WASM target |
| `darwin` | Native macOS execution through [Wendy for Mac](/docs/installation/wendy-agent-macos) |

Omit `platform` to target Linux. Existing `"wendyos"` configs are accepted as an alias and resolve to `linux` before Docker or Apple Container builds.

Use `"darwin"` for Apple Silicon Mac targets managed by Wendy for Mac. The CLI builds SwiftPM or Xcode projects on a Mac development machine, syncs the build output to the Mac agent, and starts the app as a native macOS process. Darwin apps run natively and non-containerized, so WendyOS Linux container semantics and hardware entitlements do not apply.

Minimal SwiftPM/Linux container configuration:

```json
{
  "appId": "com.example.hello-linux",
  "version": "1.0.0",
  "language": "swift",
  "platform": "linux"
}
```

Native SwiftPM and Xcode Mac apps can use Homebrew dependencies with Brew Bundle.
Place `Brewfile.wendy` at the project root for auto-detection, or set `"brewfile":
"ops/Brewfile"` to use a relative path. A plain project-root `Brewfile` is left
for developer-machine setup unless explicitly referenced. `wendy run` syncs the
Wendy Brewfile to the target Mac and Wendy Agent runs `brew bundle --file <synced Brewfile>`
before starting the app. Homebrew must already be installed on the target Mac.

## Entitlements Overview

WendyOS uses a security-first approach where applications are sandboxed by default:
- No network access unless explicitly granted
- Hardware devices (cameras, microphones, GPUs) not accessible by default
- Bluetooth and other system interfaces require explicit permission

## Available Entitlements

### Network Entitlement

Controls network access for your application.

```json
{ "type": "network", "mode": "host" }
```

| Mode | Description |
|------|-------------|
| `host` | Shares host's network stack. Required for HTTP servers and services accepting incoming connections. |
| `none` | Isolated network namespace with no network access. For offline data processing tasks. |

**Important**: Web servers and applications accepting incoming connections need `"mode": "host"`.

### GPU Entitlement

Enables GPU or board-telemetry access on supported devices.

```json
{ "type": "gpu" }
```

When enabled:
- **NVIDIA Jetson**: Adds application to video group, injects NVIDIA CDI specs, sets CUDA env vars
- **Raspberry Pi**: Exposes `/dev/vcio` (VideoCore mailbox) for board telemetry (power, voltage, temperature)
- **Qualcomm Adreno, Arm Mali (Orange Pi 5 Pro)**: Grants the DRM render node (`/dev/dri/renderD*`) and the render and video groups

**Note**: GPU entitlement behavior is hardware-specific.

### NPU Entitlement

Enables on-SoC neural accelerator access for on-device inference.

```json
{ "type": "npu" }
```

When enabled:
- **Qualcomm (Hexagon DSP)**: Bind-mounts the non-secure `/dev/fastrpc-*` nodes and `/dev/dma_heap/system`, and adds the app to the `fastrpc` and `dmaheap` groups
- **Rockchip (Orange Pi 5 Pro)**: Bind-mounts the mainline `rocket` NPU's `/dev/accel/accel*` node and adds the app to the `render` group
- **Other hardware**: No grant; the entitlement is inert

**Note**: the `-secure` FastRPC nodes are the signed-PD path and are never granted.

### Device Entitlement

Devices that a driver add-on provides, named by CDI name (`vendor/class=device`). The app gets only the devices it names.

```json
{ "type": "device", "cdi": ["hailo.ai/npu=hailo0"] }
```

- `cdi` is required and not empty.
- A named device must be declared and present. `vendor/class=all` gives every declared device that is present, and fails if none is.
- A device is offered only while its add-on is active. A missing device refuses the deploy; if it goes away later, the next start fails with `device_unavailable`. Check `wendy device drivers list`, which does not show CDI names (the add-on's documentation should).
- Needs a WendyOS image with driver device support; update with `wendy os update`.
- Add it with `wendy project entitlements add device --cdi <vendor/class=device>`; `wendy init` cannot add it.

### Camera Entitlement

Camera / V4L2 device access.

```json
{ "type": "camera" }
{ "type": "camera", "allowlist": ["by-id:usb-046d_HD_Pro_Webcam_C920-video-index0"], "format": "native" }
{ "type": "camera", "format": "pixels", "stamp": "time" }
{ "type": "camera", "format": "h264", "preset": "veryfast" }
{ "type": "camera", "format": "native", "size": "1920x1080" }
{ "type": "camera", "user": "admin", "password": "secret" }
```

| Field | Description |
|-------|-------------|
| `allowlist` | Names the cameras that this entry's `format`, `stamp`, `preset` and `size` apply to, each by its `stable_id` (a `by-id:` one preferred), device path or camera name as `wendy device camera list --json` prints them. Omit to apply them to every camera. |
| `format` | What the app's camera node carries. `"pixels"` (default): decoded pictures. `"native"`: the camera's own frames, for example Motion JPEG (MJPEG) or H.264. `"h264"`: H.264, one whole frame per buffer. Where the device encodes the `"h264"` of a camera that produces JPEG in software, the encoder runs for as long as the app reads its node. |
| `stamp` | What each frame's timestamp field holds on the node. `"time"` (default): the capture time. `"frame"`: the agent's frame number, the frame's `sample_id` in a Wendy Data episode. |
| `preset` | Only with `"format": "h264"`: how fast the software H.264 encoder works, one of `"ultrafast"`, `"superfast"`, `"veryfast"`, `"faster"`, `"fast"`, `"medium"`, fastest first. A slower preset spends more CPU on each frame for fewer bits. It applies only where the device encodes H.264 in software. One encoder serves every consumer of a camera and runs at the fastest preset any of them states, `"ultrafast"` when none states one. |
| `size` | The size the app asks of the camera, as `"WxH"`, for example `"1920x1080"`: width and height even and at least 16, at most 1920x1080. A stated size is scaled to exactly; keeping the aspect ratio is the app's business. Without the key the app has the default size. `pixels`, and `h264` the device encodes, have a `size` the camera does not list by scaling down from the smallest size it lists that covers it; `native`, and `h264` the camera produces, have only a size it lists. A `size` that is not served, or one above 1920x1080, leaves the app at the default size, and the camera's status says why. Each app has its own size: the camera is captured at the largest size the apps on it need, a `pixels` node is scaled down to its app's size, a `native` node has the capture's size, and an `h264` node the largest size among the apps that ask for H.264. |
| `user` | Username for a registered IP camera. Ignored for local cameras. |
| `password` | Password for a registered IP camera. Ignored for local cameras. |

An app gets one node per camera, at the camera's own device path. An entry's `allowlist` selects which cameras its `format`, `stamp`, `preset` and `size` apply to; an entry without one applies to every camera. An allowlist entry names a camera by any identifier `wendy device camera list --json` prints for it: its `stable_id` (`by-id:usb-046d_HD_Pro_Webcam_C920-video-index0`, with or without the `by-id:` prefix), its `path` (`/dev/video0`, or `v4l2:/dev/video0` as a campaign file writes it) or its `name`. An entry cannot be empty. Prefer a `by-id:` stable id: it follows the camera across reboots and replugging. A `by-path:` stable id follows the port the camera is plugged into, a device path can pass to another camera at a reboot or a replug, and a name is shared by every camera of the model. Two cameras of one model without distinct serial numbers share one `by-id:` name: one is listed with it and the other with a `by-path:` id, and which is which can change. Name such cameras by device path, and expect a reboot or a replug to move the settings. When the device's agent reports that it shares cameras, `wendy run` prints a line for each allowlist entry that selects no shared camera's node, and for each that names a camera that is not shared through a node, such as a network camera: such an entry configures nothing. It prints none for a Compose project, on a device that lists no camera, or when the agent does not answer within three seconds. An agent from before stable id and `v4l2:` entries matches only the exact device path or name, and an agent from before `format` and `stamp` reads neither of them nor the allowlist and gives every camera pictures stamped with the capture time; `wendy run` says so when the app asks for something the device's agent does not read. Two `camera` or `video` entries that claim the same camera must agree on `format`, `stamp`, `preset` and `size`; an entry that states a preset or a size and one that states none do not agree. Validation compares allowlist entries as written, and also knows `/dev/video0` and `v4l2:/dev/video0` for one camera, and a `by-id:` stable id with and without its prefix. Entries that name one camera by different identifiers, such as its stable id and its path, are only found on the device: there the stable id decides before the path and the path before the name, and `wendy run`, the agent's log and the camera's status say which entry decided and which was passed over. None of the four keys can be used when any of the app's camera entries has `"mode": "direct"`, and `preset` only on an entry with `"format": "h264"`.

> **Security:** `user`/`password` set here are stored in **plaintext** in `wendy.json` and deployed as-is. Prefer the interactive `wendy device camera login` command, which keeps credentials out of the app config.

### Display Entitlement

Present to a locally-attached monitor as a Wayland client (GPU-accelerated).

```json
{ "type": "display" }
```

When enabled:
- `/dev/dri` (GPU render nodes); cgroup access is `rw`, no `mknod`
- Membership in the `video` and `render` groups
- The WendyOS compositor's Wayland socket, exposed via `WAYLAND_DISPLAY` / `XDG_RUNTIME_DIR`

On NVIDIA Jetson the GL/EGL userspace is injected from the host through CDI; on Raspberry Pi the app's own mesa works against the vc4 kernel driver.

| Constraint | |
|------------|--|
| At most one `display` per app | enforced at validation |
| Display-enabled image | the Wayland socket is present only on display-enabled WendyOS images |

> **Security:** apps **without** `display` never receive `/dev/dri` — the default GPU/display sandbox is unchanged.

### Video Entitlement

**Deprecated:** Use `camera` instead. Provides access to video capture devices (USB cameras, CSI cameras).

```json
{ "type": "video" }
```

When enabled:
- Mounts `/dev` to expose all video capture devices
- Configures device permissions for video capture
- Enables V4L2 (Video4Linux2) and libcamera interfaces

### Audio Entitlement

Enables access to audio input and output devices.

```json
{ "type": "audio" }
```

When enabled:
- Mounts `/dev/snd` directory into container
- Configures ALSA device permissions
- Enables recording and playback capabilities

### Bluetooth Entitlement

Allows communication with Bluetooth devices.

```json
{ "type": "bluetooth", "mode": "kernel" }
```

| Mode | Description |
|------|-------------|
| `kernel` | Direct kernel-level Bluetooth via HCI sockets. For low-level control and custom protocol implementations. |
| `bluez` | Uses BlueZ daemon's D-Bus API. Recommended for standard Bluetooth profiles (A2DP, HFP, GATT). |

**kernel mode** adds:
- Network administration capabilities (`CAP_NET_ADMIN`, `CAP_NET_RAW`)
- Seccomp filters for Bluetooth socket operations
- Direct HCI socket communication

**bluez mode** provides:
- BlueZ D-Bus interface access
- Interaction with paired devices and Bluetooth profiles

### Display Entitlement

Present to a locally-attached monitor as a Wayland client (GPU-accelerated).

```json
{ "type": "display" }
```

The container receives:
- `/dev/dri` (GPU render nodes); cgroup access is `rw`, no `mknod`.
- Membership in the `video` group, plus the `render` group when the host has one.
- The WendyOS compositor's Wayland socket, exposed via `WAYLAND_DISPLAY` / `XDG_RUNTIME_DIR`.

On NVIDIA Jetson the GL/EGL userspace is injected from the host through the same CDI path as `gpu`; on Raspberry Pi the app's own mesa works against the vc4 kernel driver.

| Constraint | |
|------------|--|
| At most one `display` per app | enforced at validation |
| Display-enabled image | the Wayland socket is present only on display-enabled WendyOS images; on a headless image the entitlement is accepted but nothing renders |

> **Security:** apps **without** `display` never receive `/dev/dri` — the default GPU/display sandbox is unchanged.

### Notifications Entitlement

Sends operator-facing Wendy Notifications through the app's private app
connection.

```json
{ "type": "notifications" }
```

The agent/daemon mounts `/run/wendy/system` read-only and injects
`WENDY_SYSTEM_SOCKET=/run/wendy/system/system.sock`. There is one socket per
app, shared by that app's entitled services and future app-facing API
capabilities. WendyKit's public Swift operation is
`WendyNotification.send(_:)`; apps do not need to use gRPC.

The app supplies one or more user, organization team, or role selectors, plus
title/body, severity, deep link, a caller-chosen `notification_id` UUID v4
resource identity, and optional metadata. After successful creation, every
canonical UUID reuse returns `ALREADY_EXISTS` rather than replaying success; a
local validation or rate-limit rejection leaves the UUID valid for retry.
Selectors have union semantics and are limited to 100 entries before
normalization and deduplication; Cloud resolves at most 10,000
recipients. Trusted local state supplies Cloud `app_id`, stored as
`created_by_app_id`, while provisioned device mTLS supplies device and
organization identity. This entitlement never exposes the administrative
`WENDY_AGENT_SOCKET`.

### Admin Entitlement

Grants the container the wendy-agent's full gRPC over a local unix socket, exposed as `WENDY_AGENT_SOCKET` (`/run/wendy/agent/agent.sock`) — with no authentication.

```json
{ "type": "admin" }
```

An app with `admin` can start, stop, and delete apps and read all device data locally. The socket is bind-mounted only into containers that declare `admin` — that mount is the entire trust boundary — and it is never reachable off-device (a unix socket, not TCP). At most one `admin` per app.

> **Security:** `admin` is a privileged, deliberate grant equivalent to local device control. Grant it only to fully-trusted first-party apps (e.g. the WendyOS shell). Requires an agent build that serves the local socket.

### Build Entitlement

Runs a container image builder (BuildKit) inside the app container.

```json
{ "type": "build" }
```

Grants `CAP_SYS_ADMIN` and un-denies the `unshare` / `clone(CLONE_NEWUSER)` syscalls a nested builder needs (the kernel-module and `kexec` denials are kept). **Privileged-equivalent: a container→host escape surface.** Used so a device can build apps for itself (see the `claude-on-device` example). Grant only to fully-trusted, first-party apps. At most one per app; takes no parameters (`{"type":"build"}`).

## Common Configurations

### Web Server with Camera
```json
{
  "appId": "com.example.video-streamer",
  "platform": "linux",
  "version": "1.0.0",
  "entitlements": [
    { "type": "network", "mode": "host" },
    { "type": "video" }
  ]
}
```

### Machine Learning Inference Server
```json
{
  "appId": "com.example.ml-server",
  "platform": "linux",
  "version": "1.0.0",
  "entitlements": [
    { "type": "network", "mode": "host" },
    { "type": "gpu" }
  ]
}
```

### Computer Vision with GPU
```json
{
  "appId": "com.example.vision-app",
  "platform": "linux",
  "version": "1.0.0",
  "entitlements": [
    { "type": "gpu" },
    { "type": "video" }
  ]
}
```

### Voice Assistant
```json
{
  "appId": "com.example.voice-assistant",
  "platform": "linux",
  "version": "1.0.0",
  "entitlements": [
    { "type": "network", "mode": "host" },
    { "type": "audio" },
    { "type": "bluetooth", "mode": "kernel" }
  ]
}
```

### Minimal (No Hardware Access)
```json
{
  "appId": "com.example.hello-world",
  "platform": "linux",
  "version": "1.0.0",
  "entitlements": []
}
```

## CLI Commands

### Add Entitlements
```bash
wendy project entitlements add network
wendy project entitlements add gpu
wendy project entitlements add video
wendy project entitlements add audio
wendy project entitlements add notifications
wendy project entitlements add bluetooth
```

There is no `--mode` flag, and `entitlements add` does not ask for a mode: it
adds the entitlement without one. To set a mode, edit the entitlement in
`wendy.json`, for example `{ "type": "network", "mode": "host" }` or
`{ "type": "bluetooth", "mode": "kernel" }`; the Network and Bluetooth sections
above list the modes.

### Remove Entitlements
```bash
wendy project entitlements remove network
wendy project entitlements remove gpu
```

### List Entitlements
```bash
wendy project entitlements list
```

## Troubleshooting

| Problem | Solution |
|---------|----------|
| Can't access network | Add `{ "type": "network", "mode": "host" }` |
| GPU not detected | Add `{ "type": "gpu" }` (Jetson devices only) |
| Camera not found | Add `{ "type": "camera" }`, verify camera at `/dev/video0` |
| Audio permission denied | Add `{ "type": "audio" }` |
| Bluetooth operations failing | Add `{ "type": "bluetooth", "mode": "kernel" }` or `"mode": "bluez"` |

## Best Practices

1. **Least privilege**: Only request entitlements your app actually needs
2. **Start minimal**: Begin with empty entitlements, add as needed when encountering access errors
3. **Use host networking for servers**: Any app accepting incoming connections needs network entitlement with `mode: host`
4. **Document entitlements**: Explain in README why each entitlement is required
5. **Watch for port conflicts**: With host mode, app ports are exposed directly on device
