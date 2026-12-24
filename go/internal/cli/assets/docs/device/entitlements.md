# App Entitlements

Entitlements grant a containerized app access to host resources — networking, GPU, cameras, serial ports, and more. An app gets **only** what it declares; anything not listed is unavailable. Entitlements apply to WendyOS container targets (`linux`/`wendyos`) and `wendy-lite`; native macOS (`darwin`) apps run non-containerized and don't use them.

Declare them in the `entitlements` array of your `wendy.json`, or add one with `wendy project entitlements add <type>`:

```json
{
    "appId": "com.example.app",
    "platform": "linux",
    "entitlements": [
        { "type": "network", "mode": "host" }
    ]
}
```

> **Complete reference:** for every entitlement type, its options, and security notes, see [wendy.json → Entitlements](/docs/reference/app-configuration#entitlements-1). This page is a guide to the common ones and how to choose between similar options.

A device's agent ignores an entitlement type it does not know, and starts the app without that access. When the agent reports the types it supports, `wendy run` checks your `wendy.json` against them before building and stops on a type the agent does not support, suggesting `wendy device update`. Agents that predate this report are not checked.

## Generic SensorLink readings

Use `{ "type": "sensor-read" }` to read generic samples from paired SensorLink
sources through `WENDY_SENSOR_SOCKET`. This mounts `/run/wendy/sensors` read-only
and grants the app API socket group so non-root applications can connect.
The dedicated server implements only `WendySensorService.GetSensorManifest` and
`StreamSensors`; it cannot pair devices, read credentials, or manage containers.
It grants access to all paired generic channels, not a per-source allowlist.
A ROS 2 app that holds it also gets those channels as
[ROS 2 topics](/docs/advanced/clients/wendy-cli/commands/device/pair#sensor-channels-in-ros-2-apps).

Refresh the manifest after reconnecting: channel IDs belong to the current
source connection and may change. Disconnects end affected subscriptions; slow
readers are disconnected when their bounded queue fills. No old samples are
replayed on subscription. This requires an agent and CLI supporting `sensor-read`;
do not substitute `admin` when an older agent lacks the read API. See
[Read generic SensorLink samples](/docs/advanced/device/sensor-read) for source identity, API usage
and forwarding limits.

## Notifications

Use `{ "type": "notifications" }` when an app needs to alert operators through
Wendy Cloud and Companion. WendyKit is currently the only application SDK for
this API and is Swift-only. Apps in other languages must call the app-facing
gRPC service directly. See [Send notifications from a device app](/docs/guides/device-notifications)
for setup and examples, or the [Notifications API](../cloud/notifications-api.md#app-facing-api-wendysystemv1)
for the exact RPC contract.

| Boundary | Value |
|---|---|
| Read-only mount | `/run/wendy/system` (one private app-facing socket per app) |
| Injected environment | `WENDY_SYSTEM_SOCKET=/run/wendy/system/system.sock` |
| Supplementary group | GID `2000`, so non-root apps can connect without world access |
| Stable host directory | Per-app subdirectory under `/var/lib/wendy/app-system` |
| Cloud deadline | 15 seconds per `Send` call |
| Socket restoration | Recreated from persisted container labels after agent/daemon restart |

The app supplies one or more user, organization team, or role selectors plus
content, severity, deep link, a caller-chosen Notification UUID v4 resource
identity, and optional metadata. After successful creation, any canonical UUID
reuse returns `ALREADY_EXISTS` rather than replaying success. A local validation
or rate-limit rejection does not claim the UUID, so that UUID remains valid for
retry. All selector categories are unioned, normalized, and deduplicated. The
app-facing API accepts at most 100 selector entries before deduplication; Cloud
resolves at most 100 recipients for a device-app send. The agent/daemon stamps
trusted `app_id`; Wendy Cloud stores it as `created_by_app_id` and derives
device and organization identity from device mTLS. Apps without the entitlement
receive no private app connection mount, environment variable, or socket group.
The full administrative Agent socket remains separate and requires `admin`.

All entitled services in a multi-service app share the app's stable socket
directory and app identity. Running containers reconnect on their next call
after socket restoration; no redeploy is required. Stopped containers retain
their mount and can reconnect when started again. The directory remains until
the last entitled service container is deleted.

## Wendy Data (episode-write)

Use `{ "type": "episode-write" }` when an app needs to write into the device's
recorded dataset: it submits structured events or predictions to the episode
recorder. The agent gives each app a private socket and derives the trusted app
identity from that socket; the administrative agent socket is never exposed.

The name says write, because that is what it grants, and the grant is stronger
than plain logging: campaign triggers match on application event names and
prediction attributes, so an app holding `episode-write` can start recordings.
It grants no read access to any sensor. Reading is native: an app with the
`camera` entitlement opens the camera at its own device path and reads the node
the agent feeds for it. With `"stamp": "frame"` on that entitlement, each
frame's timestamp field holds the agent's frame number, which is the frame's
`sample_id` in the episode.

| Boundary | Value |
|---|---|
| Read-only mount | `/run/wendy/data` |
| Injected environment | `WENDY_DATA_SOCKET=/run/wendy/data/data.sock` |
| Supplementary group | GID `2000` |
| Maximum record | 64 KiB, versioned length-prefixed JSON |
| Acknowledgements | `buffered`, `recorded`, or `rejected` |
| Socket restoration | Recreated from persisted container labels after agent/daemon restart |

When no Episode is active, accepted records enter the bounded application
pre-roll buffer. They can trigger an armed campaign by event name or model
uncertainty. Running containers reconnect after socket restoration without a
redeploy. Apps without `episode-write` receive neither this mount nor the
environment
variable.

A `prediction` record may carry an optional `inputs` list of
`{source_id, sample_id}` naming the harness samples it was computed from (see
Wendy Sensors). The agent records the references in the Episode so
`(input, outcome)` pairs can be reconstructed offline; a record without them is
still accepted.

## Network

Use `virtual` to give the app an isolated network. Add `"internet": true` for
outbound internet connections and upstream DNS. Both are off by default.
With the current agent, the app can also resolve Wendy names and connect to
published ports on Wendy Net peers.

```json
{ "type": "network", "mode": "virtual" }
```

Declare incoming TCP or UDP ports in `ports`. Use `host` for a direct LAN listener,
`host-admin` to administer host networking, or `none` for loopback only. Omitting
the entitlement gives an ordinary container only loopback. Omitting `mode` from
a network entitlement selects host networking.

Legacy `bridge` maps to `virtual` with `"internet": true`, and legacy `mesh` to
`virtual` with `"internet": false`. See the
[network reference](/docs/reference/app-configuration#network) and
[service sharing guide](/docs/guides/wendy-net-services).

> Note: NetworkMode `none` does not support remote debugging.

### Private Avahi

Add `{ "type": "avahi" }` when an app uses Avahi through D-Bus or compatible
client libraries. Apps using their own mDNS socket do not need this grant.
Avahi does not grant network access by itself; combine it with the appropriate
private network entitlement. See the
[Avahi workflow](/docs/guides/wendy-net-services#alternative-use-private-avahi-through-d-bus).

## HTTP

Use `http` to declare a web endpoint for clients to discover. It grants no
additional network access; combine it with host networking for a container
server:

```json
[
    { "type": "network", "mode": "host" },
    { "type": "http", "port": 8080 }
]
```

With host networking, two apps cannot serve the same port. The device refuses
to start an app whose `http` or `mcp` port another app or process already
uses, and names the holder; `wendy run` stops before the build when it can
confirm the clash.

Ordinary detached agent deployments include HTTP URLs in their
[endpoint report](../clients/wendy-cli/commands/run.md#detached-output), without
checking application health. See the [full `http` reference](/docs/reference/app-configuration#http)
for discovery and attached-run behavior.

## Wi-Fi Aware

Use `{ "type": "nan" }` only when your app needs to manage Wi-Fi Aware discovery
and direct connections itself. Ordinary Wendy Net apps do not need this grant.
For an app that sends IP traffic over those direct connections, also add
`{ "type": "network", "mode": "host" }`.

This grants direct radio control to a trusted app. Wi-Fi Aware shares the device's
radio with other apps and Wendy Net, so avoid radio-wide start, stop, or reset
commands. See the [configuration reference](/docs/reference/app-configuration#nan) for the
app's control socket, interface, and reply-directory settings.

## Driver add-on devices

Use `device` to give the app the devices a driver add-on provides, named by CDI
name; see the [`device` reference](/docs/reference/app-configuration#device) and
[devices for apps](/docs/device/managing-drivers#devices-for-apps-cdi).

```json
{ "type": "device", "cdi": ["hailo.ai/npu=hailo0"] }
```

## Input

The input entitlement allows the container to access Linux input devices such as game controllers, barcode scanners, keyboards, and other devices that appear under `/dev/input/`. This is separate from the USB entitlement — USB covers `/dev/bus/usb` (raw USB access), while input covers the higher-level Linux input subsystem.

```json
{
    "type": "input"
}
```

The container receives:
- A bind mount of `/dev/input/` (including `by-id/` symlinks for stable device identification)
- Membership in the host's `input` group for device permissions
- A cgroup device rule allowing access to input devices (major 13)

### Device discovery

Event device numbers (`/dev/input/event0`, `event1`, etc.) are assigned dynamically and can change across reboots. Use a stable symlink basename under `/dev/input/by-id/` where one exists, or the evdev device's `uniq` identity, to identify devices reliably:

```
/dev/input/by-id/usb-USBKey_Chip_USBKey_Module_202730041341-event-kbd
```

### Bluetooth game controllers

BlueZ on WendyOS owns pairing, trust, and reconnect. Pair and trust the pad on
the device first (both behaviors are enabled by default):

```sh
wendy device bluetooth connect <address>
```

Then declare `{ "type": "input" }` on the service that reads the controller
and select it by `/dev/input/by-id` basename or evdev `uniq`. No controller API,
mapping service, or raw `usb` entitlement is required for standard Linux
gamepad event codes. The same input entitlement also covers a controller used
over wired USB.

### When to use input vs USB

| Entitlement | Access | Use case |
|-------------|--------|----------|
| `input` | `/dev/input/` (Linux input subsystem) | Reading input events — game controllers, barcode scanners, keyboards |
| `usb` | `/dev/bus/usb` (raw USB) | Low-level USB communication — custom protocols, firmware updates, libusb |

Most USB HID devices (scanners, keyboards) should use `input`. You only need `usb` if your app talks raw USB protocols.

## USB

The USB entitlement allows the container to access USB devices.

Wendy bind-mounts `/dev/bus/usb` when that directory exists on the host. On a
host without a USB bus, including a VM, it skips the mount so container startup
does not fail with `cannot stat /dev/bus/usb`. This grants no virtual USB devices:
an app that needs a physical camera still needs that camera and its driver, or an
explicit [simulator backend](../apps/wendy-services.md#simulation-backends).
If the USB directory appears after deployment, redeploy to mount it.

## Serial / UART

**UART access is the `serial` entitlement.** In Wendy, talking to a device over a UART means opening its serial tty node, and that is exactly what `serial` grants — so if you're looking for "UART," this is the section. It is **USB-serial only** (`ttyACM*`/`ttyUSB*`): on-board UARTs (`ttyAMA*`, `ttyS*`) are intentionally not supported, because `ttyS` shares its kernel major with a board's system-console UART and exposing it would add attack surface for no peripheral benefit. To reach a USB device with a raw protocol instead of a tty, see [USB](#usb); for HID event devices, see [Input](#input).

The serial entitlement grants a container access to a serial tty node so it can `open()` a port such as `/dev/ttyACM0` or `/dev/ttyUSB0`. The motivating case is USB-serial peripherals — for example the LeRobot SO-101 arm, whose Feetech bus servos are driven over a USB-serial adapter via `pyserial`.

```json
{
    "type": "serial",
    "device": "ttyACM0"
}
```

- **device**: A bare tty node name (not a path), matching `^(ttyACM|ttyUSB)[0-9]+$` — e.g. `ttyACM0`, `ttyUSB0`. A device that does not match this pattern is rejected at validation. The entitlement is **USB-only**: on-board UARTs (`ttyAMA*`, `ttyS*`) are not supported — `ttyS` shares its major with a board's system-console UART, so allowing it would add attack surface for no peripheral benefit.

The container receives:
- A bind mount of the named node `/dev/<device>` (e.g. `/dev/ttyACM0`)
- A cgroup device rule scoped to **exactly that device's** `major:minor` with `rw` access (no `mknod`). The node is resolved by `stat()` on the host at deploy time, so the rule grants access to that one device only — not the whole kernel major. (Expected majors: `ttyACM` = 166, `ttyUSB` = 188.)
- Membership in the `dialout` group (GID 20), which owns serial tty nodes on Debian/Ubuntu hosts

> The device must be connected when you deploy: Wendy resolves its `major:minor` at container creation and fails fast with a clear error if `/dev/<device>` is absent.

> **Replug behavior:** the cgroup rule is pinned to the `major:minor` resolved **at deploy time**. The kernel can hand a USB-serial node a different `minor` when you unplug and replug it (e.g. `/dev/ttyACM0` comes back as `/dev/ttyACM1`, or the same name with a new minor). After reconnecting the device, **redeploy the app** (`wendy run`) so Wendy re-resolves the node and rebuilds the rule — until then the container's access points at the old minor.

### When to use serial vs USB

| Entitlement | Access | Use case |
|-------------|--------|----------|
| `serial` | The kernel tty node (`/dev/ttyACM*`, `/dev/ttyUSB*`, …) | Serial ports — USB-serial adapters, microcontrollers, servo buses, GPS modules; anything `pyserial`/termios opens |
| `usb` | `/dev/bus/usb` (raw libusb, major 189) | Low-level USB protocols — custom protocols, firmware updates, libusb |

Use `serial` for serial ports and `usb` for raw USB protocols — they expose different device majors. The SO-101's `/dev/ttyACM0` is reached with `serial`, not `usb`.

> **Security note:** the cgroup rule is scoped to the named device's exact `major:minor`, so — unlike a whole-major grant — it never exposes other devices that share the major (e.g. other `ttyACM*`/`ttyUSB*` adapters on the host). The entitlement is USB-only, so it can never reach an on-board console UART. See *Replug behavior* above for why a reconnect needs a redeploy.

## Arduino UNO Q microcontroller

The UNO Q's STM32 runs an Arduino sketch next to WendyOS. Two `wendy.json` entries cover it:

- **[`mcu`](/docs/apps/wendy.json#mcu)** names the sketch folder. `wendy run` compiles it with a pinned `arduino-cli`, then flashes it before the container deploy. If the compile or the flash fails, the app is not deployed.
- **`arduino-bridge`** lets the app talk to the sketch through Arduino's router, the same Bridge that Arduino App Lab uses. Modulino modules sit on the microcontroller's Qwiic bus, so Linux reaches them only this way.

```json
{
    "mcu": { "sketch": "sketch" },
    "entitlements": [{ "type": "arduino-bridge" }]
}
```

The container receives:
- A bind mount of the host directory `/run/arduino-router`, which holds the router's socket. It is the directory, not the socket, so a router restart doesn't break the app.
- The router's `arduino-router` group.
- `APP_SOCKET=unix:///run/arduino-router/router.sock`, unless the app's `env` sets it.

> The router starts at boot and tells the microcontroller that Linux is ready, so a sketch built with Arduino's default "wait for Linux" option starts after every reboot.

> One Bridge message holds about 235 bytes (the buffer of Arduino_RPClite on the microcontroller). Send larger data in pieces.

**Troubleshooting**
- *"microcontroller is busy with another flash"*: another flash is still running after a 3-minute wait. Run again when it finishes.
- *"cannot drive BOOT0 (GPIO 37) low"*: another app holds the microcontroller's GPIO lines, for example an old OpenOCD flasher app. Stop it and run again.
- *"Warning: Arduino router is not running"*: the sketch was flashed, but it starts only once `wendyos-arduino-router` runs on the device.

## SPI

The SPI entitlement grants a container access to the host's SPI buses so it can talk to SPI peripherals (displays, ADCs, sensors, radios) through the `spidev` user-space interface at `/dev/spidev<bus>.<chipselect>`.

```json
{
    "type": "spi"
}
```

The entitlement takes no options — it grants access to the SPI subsystem as a whole.

The container receives:
- A bind mount of every `/dev/spidev*.*` node present on the host at deploy time (e.g. `/dev/spidev0.0`, `/dev/spidev0.1`)
- Membership in the `spi` group, when that group exists on the host, for device permissions
- A cgroup device rule allowing the SPI major (153) with `rw` access (no `mknod`)

### Bus and chip-select numbering

`spidev` nodes are named `spidev<bus>.<chipselect>`. The bus is the SPI controller and the chip-select picks which device on that bus you address — so `/dev/spidev0.0` is bus 0, chip-select 0, and `/dev/spidev0.1` is bus 0, chip-select 1. Your app opens the specific node for the peripheral it drives.

### Enabling SPI on the board

The `spidev` nodes only exist if SPI is enabled in the board's device tree — otherwise `/dev/spidev*` is absent and there is nothing to bind. On Raspberry Pi, enable it in `/boot/firmware/config.txt`:

```
dtparam=spi=on
```

then reboot. Confirm the nodes exist before deploying:

```
ls /dev/spidev*
# /dev/spidev0.0  /dev/spidev0.1
```

> The nodes are bind-mounted as they exist **at deploy time**. If you enable SPI (or wire up a device that adds a new `spidev` node) after the app is already running, **redeploy the app** (`wendy run`) so Wendy re-scans `/dev` and mounts the new node.

### Example

A minimal read/write with Python's [`spidev`](https://pypi.org/project/spidev/):

```python
import spidev

spi = spidev.SpiDev()
spi.open(0, 0)              # /dev/spidev0.0 — bus 0, chip-select 0
spi.max_speed_hz = 1_000_000
resp = spi.xfer2([0x01, 0x02, 0x03])
print(resp)
spi.close()
```

> **Security note:** unlike `serial` and `i2c` — which are scoped to a single named node's exact `major:minor` — `spi` is a **whole-major** grant. An app that declares it can open **every** SPI bus on the host, not just one. This is deliberate: the entitlement exposes the SPI subsystem rather than an individual bus, and a host can present many `spidev*.*` nodes whose minors are not known ahead of time. Grant it only to apps you trust with all of the device's SPI buses.

## Camera

Omit to share the camera with other apps at its shared mode (one size up to 1280x720, one rate, YUYV for cameras that produce MJPEG or H.264). `"direct"` gives this app the real device, with its own formats, sizes and controls. Only the exact value `"direct"` does; any other value also shares.

```json
{ "type": "camera", "mode": "direct" }
```

`format` and `stamp` choose what the app's camera node carries, `preset` how its H.264 is encoded, and `size` the size it is made at. All four are optional, and the defaults are what an app gets without them.

| Key | Values |
|-----|--------|
| `format` | `"pixels"` (default): decoded pictures. `"native"`: the camera's own frames, for example MJPEG or H.264. `"h264"`: H.264, one whole frame per buffer. |
| `stamp` | `"time"` (default): each frame's timestamp is its capture time. `"frame"`: each frame's timestamp field holds the agent's frame number instead. |
| `preset` | Only with `"format": "h264"`: how fast the software H.264 encoder works, one of `"ultrafast"`, `"superfast"`, `"veryfast"`, `"faster"`, `"fast"`, `"medium"`, fastest first. Without the key the entry states no preset. |
| `size` | The size the app asks of the camera, as `"WxH"`, for example `"1920x1080"`: width and height even and at least 16, at most 1920x1080. A stated size is scaled to exactly; keeping the aspect ratio is the app's business. Without the key the app has the default size. |

```json
{ "type": "camera", "format": "pixels", "stamp": "time" }
{ "type": "camera", "format": "h264", "preset": "veryfast" }
{ "type": "camera", "format": "native", "size": "1920x1080" }
```

An app gets one node per camera, at the camera's own device path. On a camera that produces H.264, `"native"` and `"h264"` both carry the camera's own H.264. Where the device encodes the `"h264"` of a camera that produces JPEG in software, the encoder runs for as long as the app reads its node, and `wendy run` says so; `"native"` and `"pixels"` run no encoder. `preset` applies only where the device encodes that H.264 in software: a slower preset spends more CPU on each frame for fewer bits. A camera has one encoder for all its consumers (apps, campaign recordings and viewers), which runs at the fastest preset any of them states, so it never costs more than the cheapest request on that camera allows, and at `"ultrafast"` when none states one. On a device that encodes with a hardware encoder or with a software encoder that takes no preset, and for a camera that produces H.264 itself, a stated preset is not applied, and `wendy run` and the camera's status say so. A camera that cannot provide the `format` asked for is served in another one, and `wendy run` says which and why. `pixels`, and `h264` the device encodes, have a `size` the camera does not list by scaling down from the smallest size it lists that covers it; `native`, and `h264` the camera produces, have only a size it lists. A `size` that is not served, or one above 1920x1080, leaves the app at the default size, and the camera's status says why. Each app has its own size: the camera is captured at the largest size the apps on it need, a `pixels` node is scaled down to its app's size, a `native` node has the capture's size, and an `h264` node the largest size among the apps that ask for H.264. `wendy run` names each node's size. An entry's `allowlist` selects which cameras its `format`, `stamp`, `preset` and `size` apply to; an entry without one applies to every camera. An allowlist entry names a camera by any identifier `wendy device camera list --json` prints for it: its `stable_id` (`by-id:usb-046d_HD_Pro_Webcam_C920-video-index0`, with or without the `by-id:` prefix), its `path` (`/dev/video0`, or `v4l2:/dev/video0` as a campaign file writes it) or its `name`. An entry cannot be empty. Prefer a `by-id:` stable id: it follows the camera across reboots and replugging. A `by-path:` stable id follows the port the camera is plugged into, a device path can pass to another camera at a reboot or a replug, and a name is shared by every camera of the model. Two cameras of one model without distinct serial numbers share one `by-id:` name: one is listed with it and the other with a `by-path:` id, and which is which can change. Name such cameras by device path, and expect a reboot or a replug to move the settings. When the device's agent reports that it shares cameras, `wendy run` prints a line for each allowlist entry that selects no shared camera's node, and for each that names a camera that is not shared through a node, such as a network camera: such an entry configures nothing. It prints none for a Compose project, on a device that lists no camera, or when the agent does not answer within three seconds. An agent from before stable id and `v4l2:` entries matches only the exact device path or name, and an agent from before `format` and `stamp` reads neither of them nor the allowlist and gives every camera pictures stamped with the capture time; `wendy run` says so when the app asks for something the device's agent does not read. Two `camera` or `video` entries that claim the same camera must agree on `format`, `stamp`, `preset` and `size`; an entry that states a preset or a size and one that states none do not agree. Validation compares allowlist entries as written, and also knows `/dev/video0` and `v4l2:/dev/video0` for one camera, and a `by-id:` stable id with and without its prefix. Entries that name one camera by different identifiers, such as its stable id and its path, are only found on the device: there the stable id decides before the path and the path before the name, and `wendy run`, the agent's log and the camera's status say which entry decided and which was passed over. None of the four keys can be used when any of the app's camera entries has `"mode": "direct"`: the app then gets the real device, and there is no node to configure. `preset` can be used only on an entry with `"format": "h264"`.

## Audio

The audio entitlement grants a container playback and capture access, both through the host's PipeWire session and through raw ALSA. One entitlement covers speakers and microphones alike.

```json
{
    "type": "audio"
}
```

The entitlement takes no options.

The container receives:
- A bind mount of `/dev/snd` for raw ALSA access
- Membership in the `audio` group (GID 29) for device permissions
- A cgroup device rule allowing the sound major (116) with `rw` access (no `mknod`)
- The host's user-session PipeWire socket, mounted at `/run/pipewire/pipewire-0`, with `PIPEWIRE_RUNTIME_DIR=/run/pipewire` set
- `PULSE_SERVER=unix:/run/pipewire/pulse-native`, when the host session exposes a PulseAudio compatibility socket

### Prefer PipeWire over raw ALSA

Both paths are granted, but they do not reach the same devices. ALSA can only see sound cards. A Bluetooth speaker or microphone has no card behind it — it exists only as a node in the PipeWire graph — so `aplay` and `arecord` cannot reach one at all.

Use a PipeWire-aware client (`pw-play`, `pw-record`) or a PulseAudio one (`paplay`, GStreamer's `pulsesink`), which covers sound cards and Bluetooth endpoints alike. Reach for raw ALSA only when you specifically need a wired card.

### When the host has no audio session

Only the socket belonging to a **user session** is mounted. WendyOS runs the session manager inside the `wendy` user's session, and a PipeWire instance without one has an empty graph — no sinks, no sources, and no PulseAudio socket beside it.

If no user session is running, the container still gets `/dev/snd` and the audio group, but no socket and no environment variables. This is deliberate: handing an app a socket onto an empty graph would give it something that looks like working audio and plays nothing. Check for `PIPEWIRE_RUNTIME_DIR` if your app needs to distinguish the two cases.

## Persist

The persist entitlement allows the container to persist data across restarts. Data is stored on the host filesystem and mounted into the container at the specified path.

```json
{
    "type": "persist",
    "name": "my-volume",
    "path": "/mnt/data"
}
```

- **name**: A unique name for the volume. Volumes with the same name are shared across apps.
- **path**: The path inside the container where the volume is mounted.

### Shared Volumes

Volumes are identified by name only (not by app ID), so multiple apps can share data by using the same volume name. This is useful for sharing caches or data between apps.

### Recommended Shared Volume Names

| Name | Path | Description |
|------|------|-------------|
| `huggingface-cache` | `/app/.cache/huggingface` | Shared cache for Hugging Face models (transformers, datasets, etc.). Avoids re-downloading large ML models for each app. |

Example for a Python ML app:

```json
{
    "type": "persist",
    "name": "huggingface-cache",
    "path": "/app/.cache/huggingface"
}
```

## Build

The build entitlement runs a container image builder (BuildKit) inside the app container.

```json
{
    "type": "build"
}
```

Grants `CAP_SYS_ADMIN` and un-denies the `unshare` / `clone(CLONE_NEWUSER)` syscalls a nested builder needs (the kernel-module and `kexec` denials are kept).

> **Warning: Privileged-equivalent: a container→host escape surface.** Used so a device can build apps for itself (see the `claude-on-device` example). Grant only to fully-trusted, first-party apps. At most one per app.
