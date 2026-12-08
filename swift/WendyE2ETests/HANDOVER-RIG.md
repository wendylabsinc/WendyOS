# Portable hardware validation rig — plan

**December 1, 2026 planning snapshot, carried forward December 4.** This is a proposed three-host × four-target bench, not existing equipment. No purchase is authorized, no hosts or boards are assigned and all twelve routes await physical qualification.

## What the rig proves

A portable, open-lid case lets CI test the complete path from a developer's native CLI to a freshly flashed device. A passing run records what was written, boots that artifact on the physical board, checks its version and exercises its peripherals. Three WendyOS targets also allow E2E to prove mesh forwarding through a middle node and recovery after a link fails.

| Native CLI host | Pi 5 | Jetson Nano | Dragonwing IQ8 | Wendy Lite ESP32-C6 |
|---|---|---|---|---|
| Mac mini M4, macOS 27 ARM64 | Flash, boot, E2E | Flash, boot, E2E | Flash, boot, E2E | Firmware, WASM, GPIO |
| Mini PC, Windows 11 x86-64 | Flash, boot, E2E | Flash, boot, E2E | Flash, boot, E2E | Firmware, WASM, GPIO |
| Mini PC, Ubuntu 26.04 LTS x86-64 | Flash, boot, E2E | Flash, boot, E2E | Flash, boot, E2E | Firmware, WASM, GPIO |

Each host runs one OS. The two x86 PCs can test different reserved targets in parallel. Flashing is serial. ARM64 Windows and Ubuntu hosts and multi-version boot are deferred.

## Connections and operation

- **Internet and test LAN.** A dedicated uplink router joins external Wi-Fi and feeds the internal router over Ethernet. The internal router provides the private 2.4/5 GHz test AP, three target Ethernet ports and an uplink to a five-port management switch. The three CLI hosts and the orchestrator use wired management. Local control stays available during test Wi-Fi and Internet outages.
- **Orchestration and inspection.** A dedicated WendyOS Pi 5 runs the orchestration Wendy App, schedules jobs and saves results. The separate Pi 5 target can be erased or power-cycled during a run. Proposed developer access follows Wendy Cloud SSH to the orchestrator, then authenticated SSH over management Ethernet to the assigned host. Qualify the second hop and app restart recovery on the bench.
- **Flashing and recovery.** A remotely selectable USB switch connects one CLI host to four outputs: Pi SD multiplexer, Nano recovery USB, Dragonwing recovery USB, and a powered hub for USB/NVMe media and the ESP32-C6. Switch the SD card to the powered-off Pi before boot. USB sticks and NVMe drives require an attended, powered-off transfer. The orchestrator has independent USB control of switch selection, target power, reset, recovery contacts, serial consoles and the programmable Bluetooth peer. Keep target power switching independent of the orchestrator and prevent USB back-power.
- **Console.** All three CLI hosts share a local four-port KVM, small monitor, keyboard and pointing device. Console switching must leave the flash USB connection intact.
- **Sensors.** Each WendyOS target gets a direct camera and microphone plus a dedicated Wendy Lite ESP32-S3 Sense partner over internal Wi-Fi using SensorLink. Pair A with Pi 5, B with Nano and C with IQ8. Each Sense has its own camera and mic. The separate ESP32-C6 is the CLI firmware/WASM target.

## Parts and cost

Gross EUR planning allowances from November 2026, assuming all equipment must be sourced. Individual figures retain their original precision. Rough totals are rounded to the nearest €100 from the underlying amounts. Shipping and labour are excluded.

| Group | Parts and individual estimates | Rough total |
|---|---|---:|
| CLI hosts | Mac mini M4 €800 · Windows mini PC €450 · Ubuntu mini PC €450 | €1,700 |
| WendyOS targets | Pi 5 kit €200 · Jetson Nano kit €250 · Dragonwing IQ8 kit €800, including supply allowances | €1,300 |
| Orchestration and network | Dedicated Pi 5 with storage, cooling and supply €200 · external Wi-Fi uplink €70 · internal router/AP €95 · management switch €50 | €400 |
| Local console | Four-port KVM €400 · 13.3-inch HDMI monitor €180 · wired input devices, adapters and cables €100 | €700 |
| Flashing and recovery | Four-host USB switch €160 · SD multiplexer and extender €141.25 · media, NVMe enclosure, SSD and powered hub €180 · switched power, isolated contacts, UARTs, RS-485, control hub and wiring €300 | €800 |
| Sensor and Lite fixtures | Three camera/mic sets with audio fixtures €90 each · three Sense kits with camera/mic, leads and mounts €40 each · ESP32-C6 with reset and GPIO fixture €60 · programmable BLE peer €60 | €500 |
| Enclosure | Portable case, removable tray, mounts and cooling €400 | €400 |

**Complete rig ≈ €5,700, or €6,900 with 20% contingency.** The IQ-8275 Starter-2 reference was €657 before German VAT (€781.83 gross). Confirm package contents, power supply and availability before a purchase decision. [Dragonwing kit listing](https://www.atestore.de/de/dragonwing-iq-8275-evk-evk-iq8275-starter-2) · [SD multiplexer reference](https://shop.linux-automation.com/catalogue/usb-sd-mux-fast_1/)

## Acceptance on a future bench

1. For each host and target, record host OS/build, device identity, artifact hash, physical write, recovery USB transitions and cold-booted version. Interrupt a flash and prove recovery. On the C6, flash firmware, upload WASM, observe a GPIO signal and repeat after reboot. Keep Swift E2E results and shell release-gate results separately attributable.
2. Reserve all three mesh nodes. Block the direct A–C path both ways, rule out alternate paths, and capture evidence that B relayed application traffic. Remove B, observe failure and restore it to prove recovery. Exercise external Wi-Fi loss, internal Wi-Fi loss and target Cloud egress loss independently.
3. Capture a known scene and audio signal on each target. Run all three Sense streams together, restart one partner and verify the other two continue. Exercise BLE discovery, a known GATT payload, disconnect and reconnect.
4. Verify the KVM at boot, host access through the Pi, serial-port mapping after restart and wired local control during WAN loss. Release runs reserve all shared resources they affect. Independent jobs can overlap only on separate targets without changing shared USB or network state.

## What the team needs to decide

| Owner | Input for a future build |
|---|---|
| CI / hardware | Inventory available hosts, boards, carriers and supplies. Confirm the exact Nano module, WendyOS image, boot media and recovery support from each native host. Confirm IQ8 kit contents and recovery tooling. Choose what to reuse or source, then size power distribution, cooling and case against the actual hardware. |
| CI / rig operator | Name the operator and bench location, confirm uplink and authorized developer/CI access, and decide whether attended media transfer meets release needs. Automatic USB/NVMe handoff would need separate design and pricing. |
| E2E | Supply staged images, apps, test identities and expected versions. Set camera/audio thresholds, define mesh relay evidence and agree which qualified routes gate releases. |
| Project owner | If the team proceeds, authorize purchase and scoped live work against named hardware. The current hand-over requires neither decision. |

Before future shared-resource use, reserve each host, target, test identity, USB switch and affected network segment before use, and release at last use. Keep the reservation record accessible to every runner that can reach the resource. No test may change shared USB/network state while another job depends on it. The hardware owners must approve and qualify actual recovery and cleanup before any route gates a release.
