# `wendy install`

Installs WendyOS onto an NVMe or SD card, fully recovers supported Jetsons over USB, or flashes Wendy Lite firmware onto an ESP32.

> **Tip:** [`wendy install`](../install.md) is the recommended, surfaced entry point for this command. `wendy os install` remains available and behaves identically — it is kept for backward compatibility and for discoverability under the `wendy os` group.

The command presents a device picker with Linux, Mac, and Microcontrollers tabs. Press Tab or Shift+Tab to switch categories, then use the arrow keys and Enter to select a device. Linux includes WendyOS targets and Linux Desktop, Mac offers Headless Mac, and Microcontrollers lists ESP32 targets with published firmware. Empty categories are hidden. When a Jetson in USB recovery mode, a Qualcomm board in EDL mode, or an ESP32-S31 in ROM download mode is connected, a Detected USB tab appears first; see [`wendy install`](../install.md). Select the device type to take the appropriate path:

- **Jetson Orin Nano / AGX Orin** -> download a recovery flashpack -> verify the module/carrier -> update QSPI and NVMe/eMMC together
- **Unitree Go2 EDU (Orin NX 16 GB)** -> download a Go2 recovery flashpack -> boot over USB recovery -> update QSPI and internal NVMe
- **Unitree G1 EDU PC2 (Orin NX 16 GB)** -> download a PC2 recovery flashpack -> boot over USB recovery -> update QSPI and internal NVMe
- **Raspberry Pi and Orange Pi targets** -> download OS image -> write to SD/NVMe -> write config partition
- **Jetson AGX Thor** -> download flashpack -> boot over USB recovery -> flash QSPI and internal NVMe
- **ESP32 targets** → detect USB serial port → download firmware `.bin` → flash over serial

```sh
# Interactive (recommended)
wendy install

# Install nightly firmware
wendy install --nightly

# Linux: non-interactive with all flags
wendy install --device-type raspberry-pi-5 --version 0.10.4 --drive /dev/disk4 --force --no-wifi

# Jetson AGX Thor: flash over USB recovery (macOS, Linux, and Windows)
wendy install --device-type jetson-agx-thor

# Orin Nano: full QSPI + NVMe recovery (macOS or Linux)
wendy install --device-type jetson-orin-nano

# Go2 EDU: full QSPI + NVMe recovery over USB
wendy install --device-type unitree-go2 --no-wifi

# G1 EDU PC2: full QSPI + NVMe recovery over USB
wendy install --device-type unitree-g1-pc2 --no-wifi

# AGX Orin: storage is mandatory non-interactively
wendy install --device-type jetson-agx-orin --storage nvme
wendy install --device-type jetson-agx-orin --storage emmc

# Explicit legacy raw-media write; QSPI is not updated
wendy install --device-type jetson-orin-nano --rootfs-only --drive /dev/disk4

# Direct install from a local image (Linux only)
wendy install path/to/image.img /dev/disk4 --force
```

> **Note:** `--device-type` is not supported for ESP32 targets. Use the interactive picker to flash an ESP32.

> **Without a terminal**, also pass a Wi-Fi choice (`--wifi`, `--wifi-ssid` or `--no-wifi`) and `--force`. See [Running without a terminal](#running-without-a-terminal).

---

## Install a pull-request build

```sh
wendy install --pr 123
```

Downloads and flashes the WendyOS image built by wendyos-builder PR #123.
PR images are **debug builds**: SSH is enabled, root login is passwordless,
and the serial console is active. They are for testing the PR on hardware —
**never flash a PR image to a production device.** Artifacts are deleted when
the PR is closed.

`--pr` is supported for Linux disk-image devices, for Jetson recovery (Orin
Nano/AGX, Go2 EDU, G1 EDU PC2 and AGX Thor) and for the Dragonwing EDL flash. PR builds publish
recovery flashpacks into the `pr/<N>/` sandbox, so `--pr` can drive a full
recovery install (QSPI+storage for Orin, QSPI+NVMe for Thor) as well as
`--pr --rootfs-only` raw imaging on Orin. It is not supported for ESP32
targets (Wendy Lite firmware is not built by the per-PR pipeline).
`--pr` is mutually exclusive with `--nightly`, `--version`, and a positional
image path.

---

## Unitree Go2 EDU

This procedure installs WendyOS on the Go2 EDU expansion dock with the Orin NX
16 GB (P3767-0000) and internal NVMe. Run the installer on an internet-connected
computer. Wendy downloads the latest Go2 recovery flashpack and writes it to the
dock over USB.

```sh
wendy install --device-type unitree-go2 --no-wifi
```

1. Power off the Go2. Connect a USB data cable to the dock’s recovery
   USB-C port beside the BAT and RJ45 connectors.
2. Disconnect the dock's BAT power. Press and hold the recessed recovery button
   near RJ45 with a SIM eject tool. Reconnect BAT while holding the button, wait
   about two seconds, then release it.
3. Confirm the cable is connected to the intended Go2 dock. APX identifies
   the Orin NX module and USB location. Identify the carrier physically.
4. Confirm the erase of QSPI and the internal NVMe. Keep the cable connected
   through the recovery boot, firmware and NVMe writes, and final status.

Wendy sends the recovery payload over USB with the Jetson RCM protocol. The
recovery initrd exports USB mass-storage disks for firmware handoff, NVMe write
and final status. The CLI shows each step and byte progress during the NVMe write.

For local Builder testing, pass `--flashpack ./go2.flashpack.tar.zst` to use a
Go2 flashpack from disk.

---

## Unitree G1 EDU PC2

Use this procedure for the G1 EDU development computer with an Orin NX 16 GB
(P3767-0000) and internal NVMe. Save the running PC2 system and firmware
before accepting the erase prompt. From an internet-connected computer, run:

```sh
wendy install --device-type unitree-g1-pc2 --no-wifi
```

1. Locate the PC2 flashing connector below the PWR and REC buttons in the
   rear electronics compartment. Use a USB 2.0 data cable to keep both stages
   of recovery on the same host USB path.
2. Switch on the G1 and check that three PC2 lights are steady. Hold the
   two PC2 buttons together for two seconds.
3. Let go of PWR while continuing to hold REC. When only two lights are
   visible, take your finger off REC.
4. Confirm the selected unit and approve the QSPI and NVMe write. Leave the
   USB cable in place while the installer writes the firmware and NVMe and
   collects the final status.

For development, `--flashpack ./g1.flashpack.tar.zst` loads a local G1 PC2
archive. For agent-only setup on the existing Unitree OS, use the
[G1 agent guide](/docs/installation/wendy-agent-unitree-g1).

---

## ESP32 (Wendy Lite) path

### 1. Device detection

The CLI scans for either the ESP32's native USB Serial/JTAG interface or the Silicon Labs CP210x USB-to-UART bridge used on many Espressif development boards:

| Platform | Expected path |
|----------|---------------|
| macOS | `/dev/cu.usbmodem*` or `/dev/cu.usbserial*` |
| Linux | `/dev/ttyACM0` or `/dev/ttyUSB0` (typical) |
| Windows | `COMN` (e.g. `COM7`) |

When both transports are connected, the installer always prefers native USB. A CP210x ID identifies a generic UART adapter rather than a confirmed ESP32, so the CLI treats it as an install candidate and verifies the chip model through the ROM bootloader before writing firmware.

UART is a flashing transport only: Wendy Lite's runtime USB connection uses the ESP32's native USB Serial/JTAG interface. The installer warns when it selects UART and, when no Wi-Fi network is configured in an interactive install, requires explicit confirmation before continuing.

If no device is found, the CLI prints instructions for entering bootloader mode:

```
No ESP32 device detected.
Make sure your ESP32 is connected via USB and in bootloader mode.
To enter bootloader mode: hold the BOOT button, press RESET, then release BOOT.
```

### 2. Firmware resolution

Firmware versions are served from the same manifest used for WendyOS images. With `--nightly`, the latest nightly build is used instead of the latest stable.

Boards without published firmware are omitted from the picker. Immediately before any chip-specific initialization or flash erase, the ROM bootloader's detected chip model is checked against the selected board; a mismatch is rejected before firmware is written. Wendy Lite currently supports ESP32-C5, C6, C61, P4, and S3 targets.

### 3. Serial flash protocol

The CLI implements the ESP32 ROM bootloader protocol directly over the USB serial port — no `esptool` dependency required. It supports both connection styles (a chip's native USB port and a CP210x USB-to-UART bridge), selecting the correct reset sequence for each. Progress is reported as blocks written / total blocks in the terminal.

### 4. Post-flash

For ESP32-P4 releases that include an ESP-Hosted radio image, connect the P4
over native USB. After flashing and booting the P4, the installer checks the
radio's build ID. It downloads and installs the companion image over
ESP-Hosted OTA when the ID differs and verifies the new ID after reboot.

The device reboots automatically using the reset sequence appropriate to its native USB or UART transport. Before flashing, the CLI embeds the selected WiFi credentials, device name, and pre-enrollment state into the firmware image's `wendy_conf` partition.

To provision WiFi after first boot, use `wendy device wifi connect`.

---

## Linux (WendyOS) path

For Raspberry Pi and Orange Pi devices—and Orin with `--rootfs-only`, the interactive flash-mode choice "OS image only", or a version that predates recovery flashpacks—the install path writes a disk image to a selected SD card, NVMe drive, or USB-attached enclosure:

1. **Resolve version** — `--version` if provided, otherwise latest (or nightly with `--nightly`).
2. **Resolve drive** — `--drive` if provided, otherwise an interactive picker of external drives. Without a terminal, `--drive` is required. Internal drives require `--yes-overwrite-internal` in non-interactive mode; in interactive mode the user must type the device path to confirm.
3. **Choose the image and check the drive** — the SD or NVMe image is picked for the drive (asking only when a USB drive could be either), and a drive too small for it is refused before any first-boot question.
4. **Settle first boot, then confirm** — Wi-Fi comes from the flags or is asked for, then device access, then the device name. A summary of what first boot will apply is printed, with the Cloud line `will pre-enroll` or `not enrolled`. Only then is the erase confirmed (`--force` skips the question).
5. **Pre-enroll** — only after the confirmation does Wendy Cloud reserve the device name and issue the enrollment credential, so a declined or refused install leaves no name reserved. If this fails, a run without a terminal stops; in a terminal you can continue without enrollment.
6. **Download and verify the image.** Downloads are cached for reuse. When a manifest checksum is available, a mismatched cached image is downloaded again; a mismatched download stops the install. See [image caching](/docs/advanced/wendyos/flashing#caching).
7. **Write the image.** Writes with elevated privileges and a progress bar, after checking the [drive size](/docs/advanced/wendyos/flashing#drive-size-check). If a block-map write fails, the CLI rechecks the cached image before attempting a full write. A checksum mismatch removes the file and stops the install; run it again to download a replacement. A failed full write also stops the install. See [flashing details](/docs/advanced/wendyos/flashing).
8. **Write config partition** — downloads the latest `wendy-agent` for the image's channel (nightly with `--nightly`, otherwise stable) and CPU, writes it along with any pre-seeded WiFi credentials and device name to the config partition on the newly written drive, then prints one line naming what was written. Skipped silently on platforms that don't support config-partition writes. The OS image is already on the drive by this point, and the device boots regardless of this step — it runs the agent baked into the image and fetches updates and configuration after first boot. When provisioning was **not** explicitly requested, a failure here is advisory: a warning is printed and the install is still reported as successful. When `--binary`, `--wifi`, `--device-name`, or `--pre-enroll` **was** requested and could not be applied, the install exits non-zero (see the exit-code note below). On an interactive terminal the CLI offers to retry the write after each failed attempt (useful after, e.g., re-seating an SD card whose config partition couldn't be located); non-interactively it prints guidance and does not retry.
9. **Eject** — the drive is ejected automatically after writing.

> **Exit code:** `wendy install` exits `0` when the OS image was written to the drive and any explicitly requested provisioning (`--binary`, `--wifi`, `--device-name`, `--pre-enroll`) was applied. It exits non-zero when the image itself could not be written, or when provisioning was explicitly requested but could not be applied — in the latter case the drive is still ejected first and the OS image is already safely on it, and the error names the image, version, and drive to make that clear, so the values can be re-applied with another `wendy install` or configured after the device boots. Unrequested provisioning (e.g. a failed agent-binary download when none of those flags were given) remains advisory: a warning is printed and the command exits `0`.

> **Provisioning retry:** When the config-partition write fails on an interactive terminal, the CLI asks `Retry writing provisioning data to the config partition?` after each attempt. Answering yes re-attempts the write (download + config-partition write); answering no, or running non-interactively, prints guidance and stops retrying — the command then exits non-zero if provisioning was explicitly requested (`--binary`, `--wifi`, `--device-name`, `--pre-enroll`), and successfully otherwise. The OS image is already on the drive either way.
>
> If the drive drops off the bus during the write (a USB enclosure resetting shows up as `device not configured` on macOS, or the disk node disappearing), retrying the same device path cannot work, so the CLI says the drive disconnected and asks you to unplug it and plug it back in before answering the prompt. A retry then waits up to two minutes for the drive to reappear and finds it again by the identity it recorded right after imaging: its size, the GPT GUIDs of the image just written (the config partition's GUID on macOS and Linux, the disk GUID on Linux and Windows), and its serial number and model where the OS reports them. The drive may come back under a different device path (for example `/dev/disk9` instead of `/dev/disk8`). Provisioning data is written only when exactly one attached drive matches; if none does, the prompt is shown again, and if several do (two drives written from the same image and of the same size), the CLI names them and writes to none. If the identity could not be recorded before the disconnect, the CLI does not offer a retry at all. A drive that disconnected and was not found again is not ejected, since its old device path may by then belong to another disk.

## Start the device Closed

`--close` writes an access file to the config partition: at first start the device is Closed and this computer's local key ([`wendy auth local-key show`](../auth/local-key.md)) is its only owner (see [`wendy device access`](../device/access.md)). It needs `--device-name` and works on the boards flashed over USB (Jetson Orin full recovery, Thor, Dragonwing): after flashing, the install waits for first boot and fails unless the device reports Closed with this computer's key as owner, because an agent that predates access shapes ignores the file and boots Open. Drive installs (SD card, NVMe, Orin rootfs-only) refuse it, since this computer cannot see that first boot: install without `--close`, then run `wendy device access close` after first boot. Wendy Lite, Linux Desktop and Headless Mac installs refuse it, as does a direct `[image] [drive]` install. `--close` does not pre-enroll: it refuses `--pre-enroll` and skips the pre-enrollment offer; the owner enrolls the device later with `wendy device enroll`.

## Jetson Orin full recovery path

New Orin releases default to full USB recovery on macOS, Linux, and Windows. Supported hardware is intentionally exact:

- Orin Nano P3767-0005 on P3768-0000, NVMe.
- AGX Orin P3701-0005 on P3737-0000, NVMe or eMMC.

The CLI RCM-boots a signed recovery initrd, correlates its mass-storage LUNs to the selected physical USB port and session, and reads `device.json` before any persistent write. A module/carrier mismatch aborts before the flash-package handoff. It then writes/ejects the flash package, writes the target storage (NVMe or eMMC, exported as a second disk of the same USB device) according to the signed partition layout, collects device logs, and reports success only when the final status is `SUCCESS`. With a recovery initrd that advertises single-enumeration support, the Jetson keeps one USB connection and switches the disks’ media in place. Older recovery packages continue using their existing disconnect/reconnect handoffs.

Full recovery erases QSPI and every partition on the chosen storage, including `/data`. After the handoff, the first Ctrl+C warns that the device may be partially written; a second Ctrl+C confirms the abort. If the Jetson reboots into USB recovery mode mid-flash, the install stops and has to be started again; with single enumeration, the CLI also prints a reconnect hint when the flashing gadget stays off USB. On Windows, the first flash installs a WinUSB driver for the Jetson recovery device and raw disk writes require elevation — expect a single administrator (UAC) prompt as soon as the flash mode is settled for a Jetson Orin target (answered at the interactive flash-mode question, or pinned by `--rootfs-only`/`--storage emmc`/a non-interactive run); accepting it continues the command, including the remaining setup questions, in a new elevated console window. If Windows offers to format one of the Jetson's flashing disks mid-flash, always choose Cancel. On macOS, `wendy` claims the flashing disks so macOS neither mounts them nor reports them as unreadable; if such a prompt still appears, choose Ignore, as Eject interrupts the flash. On Linux, the `eject` tool must be installed (Debian/Ubuntu: `apt install eject`); with an initrd that supports single enumeration, the CLI checks for it before the command handoff and stops the install if it is missing.

Orin recovery retains the schema-v2 flashpack format. Published command packages default to the legacy USB handoff, so existing CLIs can still use them. A newer CLI validates the initrd’s identity and optional capability, then selects single enumeration by adding `conf/usb-mode` through an ext4 library to a private copy; the downloaded cache is preserved. Packages already selecting single enumeration need no editing and require a capable initrd. Unsupported modes are refused before the command handoff.

`--drive`, `--no-bmap`, and `--yes-overwrite-internal` apply only with rootfs-only imaging. eMMC has no rootfs-only mode. Rootfs-only emits a warning because it does not update QSPI. Versions that predate recovery flashpacks fall back to their legacy SD/NVMe image automatically (with a warning; `--rootfs-only=false` turns the fallback into an error); a recovery-capable flash never falls back to raw imaging on failure.

## Jetson AGX Thor recovery flash path

Jetson AGX Thor does not use the drive-writing flow. Selecting `jetson-agx-thor` downloads the Thor flashpack, asks you to put the board into USB recovery mode, scans for the recovery-mode Jetson, then performs:

1. **Stage 1 RCM boot** — sends the Thor recovery payload over USB.
2. **Stage 2 partition flash** — flashes QSPI and the internal NVMe through the Thor flashing gadget. Expect around 25 minutes: USB transfers and device-side writes are deliberately serialized (concurrent USB access could crash the flash tooling, most notably on macOS), so this stage does not parallelize.
3. **Power-cycle** — after a successful flash, power-cycle the Thor out of recovery mode to boot WendyOS.

The CLI prompts for confirmation before erasing the Thor. No external USB drive is selected, and `--drive` does not apply to this path. On Windows, installing or updating the USB driver requires administrator approval (UAC).

### Stage 2 flash errors and recovery

A Stage 2 failure can leave the Thor booting only into the UEFI shell; the CLI prints a recovery guide when that is possible. In all of the cases below, the fix ends the same way: power-cycle the Thor back into USB recovery mode and re-run `wendy install`.

| Error | Meaning |
|---|---|
| `No flash progress for 15m0s — assuming bootburn is stuck and aborting it.` | The stall watchdog killed a flash that moved no data and logged nothing for 15 minutes (a wedged flash would otherwise hang forever). |
| `the wendy flash tooling crashed mid-write` | A flash helper process crashed; the full crash report is in the flash log. |
| `a device-side write command failed mid-flash` | A write on the Thor itself failed (bad image, full or failing NVMe) — check the flash log's `Command failed` line for the specific cause before retrying. |
| `USB access denied opening the flashing gadget` | Linux: install the wendy udev rule (USB vendor 0955) or run with sudo. macOS: quit whatever holds the gadget (e.g. `adb kill-server`). |

Every failure prints the path of the full flash log (`thor-flash-<timestamp>.log`), which contains the complete tooling output.

## Dragonwing path

```sh
wendy install --device-type dragonwing-iq-8275
wendy install --device-type dragonwing-iq-9075
```

For a step-by-step guide with photos, see [Qualcomm Dragonwing IQ8 and IQ9](/docs/installation/wendyos-qualcomm-dragonwing).

Connect the USB0 (USB-C) port, power off, set DIP switch 3 ON, and power on. Wendy downloads and verifies the bundle, then reads the board's chip id before writing anything and refuses the flash if it belongs to a different Dragonwing. A board that does not answer, or reports an id Wendy does not know, is flashed anyway after a caution — verification only happens when the board answers. Set DIP switch 3 OFF and power-cycle after success.

On the IQ8, after WendyOS boots, move the computer cable from USB0 (USB-C) to USB2 (micro-USB) for normal USB networking and CLI access. USB0 remains the EDL/recovery port. The IQ9 gadget port is unchanged.

**An EDL flash is a factory reset.** Both OS slots, the config partition and `/data` are rewritten, so device identity, cloud enrollment, saved Wi-Fi and application data are discarded and the board comes back as a new device.

`/data` is blanked rather than overwritten: the flash clears the head of the filesystem and the device recreates it on first boot. That makes the old contents unreachable, but it is not a secure erase — blocks behind the superblock are only overwritten as they are reused. Do not rely on it before handing a board to someone else.

Provisioning works as it does on Thor: the bundle ships no config image, so wendy builds one on the host and programs it into the config partition. `--wifi`, `--device-name` and `--pre-enroll` all apply, and a freshly downloaded `wendy-agent` is seeded on every flash.

## Arduino UNO Q path

```sh
wendy install --device-type arduino-uno-q
```

The UNO Q is flashed over EDL, short for Emergency Download Mode, like the Dragonwing boards, with the same chip-id check, factory reset and provisioning.

Find the small **10-pin header labelled `JCTL`** near the USB-C socket. The **EDL pins are the pair at the end of JCTL farthest from USB-C**, circled in orange in [Arduino's pin-location photo](https://raw.githubusercontent.com/arduino/docs-content/main/content/software/app-lab/assets/flashing/flashing-pins.png).

1. Unplug the board.
2. Connect those two pins together using a jumper cap or a female-to-female jumper wire. This is what "shorting the pins" means.
3. Keep them connected while plugging the USB-C cable into your computer. Wendy detects the board in EDL mode and continues.
4. After flashing succeeds, unplug the board, remove the jumper and reconnect it to boot WendyOS.

You can remove the jumper once the board is detected in EDL mode. It stays in EDL until restarted without the pins connected. See [Arduino's flashing guide](https://docs.arduino.cc/software/app-lab/configure/flash/) for the illustrated instructions.

The UNO Q keeps its boot firmware on the same eMMC, so the flash also rewrites it (with Arduino's own ABL and U-Boot) and replaces the Debian image, which Arduino's flasher restores.

## Linux Desktop / Headless Mac path

Choose **Linux Desktop** or **Headless Mac**, or pass `--device-type linux-desktop` or `--device-type headless-mac`, to print an `agent.sh` install command.

The Linux command enables network access. On Mac, choose **Allow Other Devices** when Wendy Agent opens. Run `wendy discover` after installation.

Accept [pre-enrollment](#pre-enrollment) or pass `--pre-enroll` to include a token that enrolls the agent on first startup. Run the printed command within one hour, before the token expires. See the [Linux installation guide](/docs/installation/linux) for setup details.

### Privileges

Thor flashing talks to the board's USB recovery device directly (an in-process libusb handle), so — unlike the SD/NVMe disk-image path, which shells out to `sudo` only for the disk write — the **whole command must run as root**.

`wendy install` handles this for you: when it is not already running as root it re-executes itself under `sudo` **before** the recovery briefing, so you are prompted for your password up front rather than hitting a permission error partway through the flash. The elevated run reuses the already-downloaded flashpack (no re-download) and skips straight to the Thor flow.

- **macOS** — always elevates when not run as root; the OS binds its own driver to the recovery device, so there is no non-root path.
- **Linux** — if the wendy udev rule (`70-wendy-jetson.rules`, installed by the deb/rpm package; `wendy install` prints the commands to add it by hand) is present, the flash runs as your user with **no prompt**. Otherwise it re-execs under `sudo`.
- **Non-interactive** (CI, no terminal on stdin) — the CLI cannot prompt for a password, so it exits with instructions to re-run under `sudo` (Linux: or install the udev rule) instead of hanging.

### WiFi pre-configuration

```sh
# Single network
wendy install --wifi-ssid MyNetwork --wifi-password hunter2

# Multiple networks, highest-priority first
wendy install \
  --wifi "ssid=Home,password=hunter2,priority=100" \
  --wifi "ssid=Office,password=corp,priority=50" \
  --wifi "ssid=Cafe,hidden=true"

# Install without WiFi; reach the board over Ethernet or USB
wendy install --no-wifi
```

`--wifi-ssid` without `--wifi-password` checks the system keychain (macOS) first, then prompts. Without a terminal it stops instead of assuming an open network; use `--wifi ssid=<name>` for an open one. In interactive mode without any `--wifi` flags, the CLI asks whether to configure WiFi and offers to scan nearby networks. If the scan fails or finds no networks, you can choose to enter credentials manually or skip WiFi setup entirely (configure later with `wendy device wifi connect`). Without a terminal and without a WiFi flag, the install stops before anything is downloaded or erased.

> **Note:** When a password is entered at an interactive prompt, the input is masked — characters appear as `•` so the password is never displayed in plaintext on screen.

The `--wifi` flag accepts `key=value` pairs separated by commas. Keys: `ssid` (required), `password`/`pass`/`psk`, `priority` (integer), `hidden` (true/false), `security` (e.g. `wpa2`). Commas inside values can be escaped with `\,`.

### Pre-enrollment

```sh
wendy install --pre-enroll
```

In a terminal, choose **Cloud Enrolled** to enroll in your Wendy Cloud organization, **Privately Owned** to use this computer's local owner key on supported USB flashes, or **Unsecured / Open** to allow anyone who can reach the device to connect. Cloud enrollment prompts for login when needed. `--pre-enroll=false` skips the access prompt.

Without a terminal, run `wendy auth login` before using `--pre-enroll`. WendyOS images also require `--device-name`; interactive installs ask for it. With `--cloud-grpc`, log in to that Cloud endpoint beforehand.

### Flags reference

| Flag | Default | Description |
|------|---------|-------------|
| `--binary` | — | Path to a local Linux ELF `wendy-agent` binary; skips the agent download and requires matching ARM64 or x86_64 architecture |
| `--nightly` | false | Use nightly/pre-release builds |
| `--pr` | — | Install from wendyos-builder PR #N (mutually exclusive with `--nightly`, `--version`, positional path; not supported for ESP32 targets) |
| `--device-type` | — | Device type from manifest (Linux targets only, e.g. `raspberry-pi-5`; not supported for ESP32 targets: `esp32-c5`, `esp32-c6`, `esp32-c61`, `esp32-p4`, `esp32-s3`) |
| `--version` | latest | WendyOS version to install (Linux only) |
| `--flashpack` | — | Local Go2 EDU or G1 EDU PC2 USB recovery archive (`.tar.zst`) |
| `--drive` | interactive | Target drive path (e.g. `/dev/disk4`) |
| `--rootfs-only` | false | Explicitly write only an Orin SD/NVMe image; QSPI is not updated |
| `--force` | false | Skip confirmation prompts; required without a terminal |
| `--yes-overwrite-internal` | false | Required to wipe a non-removable drive non-interactively |
| `--wifi-ssid` | — | Pre-configure a single WiFi network |
| `--wifi-password` | — | Password for `--wifi-ssid` |
| `--wifi` | — | Pre-configure one WiFi network; repeatable |
| `--no-wifi` | false | Install without WiFi; without a terminal, this or `--wifi`/`--wifi-ssid` is required |
| `--device-name` | interactive | Auto-generated without a terminal. Set device name on first boot (lowercase letters, digits, hyphens; must start with a letter, 3–55 chars) |
| `--driver` | — | Repeatable driver name. Download before flashing and upload after first boot. Requires `--device-type` and `--device-name`; keep the device connected over USB or LAN. |
| `--pre-enroll` | auto | Pre-enroll with Wendy Cloud. For WendyOS/Jetson targets, embeds a certificate during imaging. For Linux Desktop / Headless Mac, mints a short-lived token printed with the `agent.sh` one-liner. |
| `--cloud-grpc` | auto | Cloud gRPC endpoint of the auth session to use for pre-enrollment (applies to both drive imaging and Linux Desktop / Headless Mac); defaults to the session set via `wendy auth use`. |
| `--storage` | auto | Storage variant: `nvme`/`sd` for raw imaging; AGX Orin recovery requires `nvme` or `emmc` non-interactively |
| `--no-bmap` | false | Disable bmap-accelerated flashing even when a block map is available |

To manage the device through Wendy Cloud later, [enroll it](../device/enroll.md)
if you did not choose `--pre-enroll` during installation. Local app development
does not require Cloud enrollment.

## Running without a terminal

Prompts need a person at a terminal, which means the command was typed in one: its input comes from the terminal. Output may still go to a pipe or a file (`wendy install | tee install.log`). The prompts are then drawn on stderr, or on the terminal itself when stderr is redirected too (on Windows, keep stderr on the console). The first-boot summary and the warning before each erase appear there as well, and the output still gets them.

Without a terminal on the input (CI, an agent's shell), nothing is asked, and every answer must come from a flag:

| Question | Without a terminal |
|---|---|
| Device | `--device-type` is required. |
| Drive (SD card, NVMe) | `--drive` is required. |
| First-boot WiFi | `--wifi`, `--wifi-ssid` or `--no-wifi` is required; the install stops before downloading or erasing anything otherwise. |
| Device name | Auto-generated unless `--device-name` is given. |
| Erase and ready confirmations | `--force` is required. |
| Internal drive | `--yes-overwrite-internal` is required. |
| Several boards in recovery or EDL mode | Connect only the one to flash. |

Before anything is erased or flashed, the first-boot settings are on screen; passwords are never printed. Answered questions stay as one line each:

```text
? Wi-Fi: MyNetwork, Cafe (open)
? Device access: Cloud Enrolled (Wendy Labs, Inc.)
? Device name: lab-pi
```

Settings that come from flags, including `--force` runs, show as one line:

```text
› First boot: name lab-pi · Wi-Fi MyNetwork, Cafe (open) · Cloud not enrolled
```

The Cloud part says `will pre-enroll` when pre-enrolling and is left out for Wendy Lite. Jetson and Dragonwing flash logs start with the same settings.

## Agent-driven installation

`wendy install plan` and `wendy install verify` also work under the `wendy os install`
alias. Both emit JSON. Planning is read-only; it resolves a published release and
returns the installation method, erase scope, requirements and CLI argument array.

```sh
wendy install plan --device-type raspberry-pi-5 --drive <confirmed-drive>
wendy install plan --device-type jetson-orin-nano --carrier developer-kit --storage nvme
wendy install plan --device-type unitree-go2 --carrier go2-edu
wendy install plan --device-type unitree-g1-pc2 --carrier g1-pc2
wendy install plan --device-type unitree-g1
wendy install verify --address <expected-device> --expected-os-version <version> --expected-device-type <board>
```

Planning supports Pi 3/4/5, Orange Pi 5 Pro, Orin/Thor developer kits, published Go2 EDU and
G1 EDU PC2 flashpacks, and G1 or Linux agent installs. Jetson developer-kit plans require
`--carrier developer-kit`. The explicit `unitree-go2` target selects the Go2 EDU
carrier. Raw-media plans require a drive from `wendy os list-drives --all --json`
before returning a write command. `--rootfs-only` leaves Orin QSPI unchanged.
The write still runs through the regular installer in a terminal.

Verification never picks a device for you. Use `--expected-public-key` to pin
a previously observed identity, `--require-enrollment` when Cloud enrollment was
requested, and `--timeout` for a deadline of at most one minute (default 15s).
It exits nonzero for an unreachable target or unmet expectation and reports
`application: "not_checked"`; application health needs a separate check.
For agent-only targets, omit WendyOS version/type expectations.

`--address` takes a hostname, an IP address or `host:port`. For a device on USB,
pass the link-local address `wendy discover` prints, zone included
(`fe80::…%en31`). `--expected-os-version` matches both the bare release the
installer prints (`0.19.5`) and the `WendyOS-0.19.5` form the device reports.

See [agent-assisted setup](/docs/installation/agent-assisted-setup) for the MCP
tools and the complete sequence from hardware identification to first application.

## Local agent binary

Pass `--binary /path/to/wendy-agent` to install a local build instead of downloading the latest agent release. This works for WendyOS disk images and USB recovery installs. It does not apply to ESP32 firmware or the Linux Desktop / Headless Mac install instructions.

The file must be a 64-bit little-endian Linux ELF executable for ARM64 or x86_64. Wendy checks the architecture before writing the image. Disk installs use the GPT root partition architecture when present, otherwise the selected device type. With positional `[image] [drive]` arguments, the image must have an architecture-specific GPT root partition; an unknown or ambiguous architecture is rejected.

```sh
wendy install --device-type raspberry-pi-5 --binary ./wendy-agent-linux-arm64
wendy install ./image.img /dev/disk4 --binary ./wendy-agent-linux-arm64 --force
```

The local bytes are kept for provisioning retries. If the binary cannot be written to the config partition, the command exits non-zero.
