# World simulation development

Run from the repository root on Linux or macOS with Python 3.11+ and the Go
version in `go.mod`. The default suite needs no device, VM, Docker, model weights,
or firmware download. Results and logs go into a new directory under `/tmp`.

```sh
python3 go/world/simlab/run.py
python3 go/world/simlab/run.py --list
python3 go/world/simlab/run.py --device go2 --repeat 3
python3 go/world/simlab/run.py --tier all --seeds 1,7,42 --race
python3 go/world/simlab/run.py --capability sensorlink.world-recovery
```

`capabilities.json` names each behavior, its exact tests, and its evidence limits.
`report.json` records fresh passes, failures and capabilities not selected, plus
the checkout revision, local changes, seeds and commands. Missing tests, skips,
failed builds and timeouts fail the run. `--out` selects a new directory outside
the repository. CI runs both tiers twice and retains their reports.

To develop a feature, add a failing behavioral test beside the implementation,
register its exact name in `capabilities.json`, and run its `--capability` until
it passes. Then run the device suite and the seeded spatial tier. Use simulator
measurements as inputs and ground truth only for scoring. Keep assertions about
observable behavior, including stale data, disconnects and recovery.

The fast tier includes Go2 controller contracts, loopback ONVIF cameras,
SensorLink TCP interoperability and World observation expiry. The spatial tier
scores generic camera/robot models. Neither tier runs Go2 locomotion physics,
ESP32 instructions, vendor IP-camera firmware, or a complete camera-to-Go2 mission.
The existing `integration/xiaofire` runner owns the heavier firmware/Go2 scenario.

## Updating simulated devices

`firmware.py` manages separate local instances of `go2`, `ip-camera`, and
`esp32-sensorlink`. An update copies and verifies supplied build artifacts, boots
the candidate, and activates it only after its readiness check passes. The
previous build remains available for rollback. Failed updates preserve the active
build. This is host-side simulated build replacement, not vendor OTA.

```sh
python3 go/world/simlab/firmware.py --state /tmp/world-lab --device robot update /path/to/build.json
python3 go/world/simlab/firmware.py --state /tmp/world-lab --device robot status
python3 go/world/simlab/firmware.py --state /tmp/world-lab --device robot boot --seconds 60
python3 go/world/simlab/firmware.py --state /tmp/world-lab --device robot rollback
```

Updates run a bounded boot check and stop the candidate before committing it.
`boot` keeps the active build running for a test session. Close a session before
updating that device. `update --fault interrupted-transfer` and
`update --fault failed-boot` inject failures before activation. These faults test
the host lifecycle, not flash electrical behavior or a vendor bootloader.

A supplied-build manifest has this shape. Replace paths, digests and the readiness
text with values from your build. File paths are relative to the manifest.
Argument arrays execute directly, without a shell; `{name}` is a copied artifact.
All simulator dependencies must already be installed. Commands must launch local
simulators, never physical-device flash tools.

```json
{
  "schema": "wendy.simulator-build.v1",
  "device_kind": "esp32-sensorlink",
  "version": "camera-dev-2",
  "backend": "process",
  "files": {
    "emulator": {"path": "esp32-emulator", "sha256": "<SHA-256 of emulator>"},
    "flash": {"path": "blank-flash.bin", "sha256": "<SHA-256 of flash>"},
    "elf": {"path": "wendy_mcu.elf", "sha256": "<SHA-256 of ELF>"}
  },
  "boot": {
    "argv": ["{emulator}", "--chip", "esp32s3", "--firmware", "{flash}", "--elf", "{elf}", "--net", "user,restrict=yes", "--psram-size", "8M", "--timeout", "15s", "--log-color", "never"],
    "ready_text": "listening on port 5054",
    "timeout_seconds": 25
  }
}
```

The ESP32 example uses the emulator interface in `integration/xiaofirmware` and
checks management startup only. Add its camera peripheral/stimulus arguments and
assert SensorLink output for camera features. Supply a newly merged flash image
and matching ELF for each firmware build; the lab runs copies and leaves originals
untouched. Per-boot flash writes are discarded. Persistent NVS migration and real
OTA partition transitions need an emulator-specific test.

For Go2, use a supplied controller executable or launcher with its own readiness
check. The existing Go2 simulator does not execute proprietary Unitree firmware.
For an IP camera without a runnable firmware emulator, use an explicit model:

```json
{
  "schema": "wendy.simulator-build.v1",
  "device_kind": "ip-camera",
  "version": "camera-model-2",
  "backend": "model",
  "reason": "No executable vendor firmware backend",
  "capabilities": ["onvif", "rtsp"]
}
```

A model records lifecycle and declared capabilities only; it does not implement
those protocols. It reports `modeled`, while an executed build reports
`supplied-build`. Process failure never falls back to a model. Readiness text is
a build-specific boot check, not proof of World behavior.

Feature tests can use `with Lab(state_dir).boot(device) as session:` to run real
protocol assertions against a supplied build while it is alive. The context owns
and stops its process group. The library lives in `simlab.firmware` when
`go/world` is on `PYTHONPATH`. Run its own regressions with:

```sh
python3 -m unittest discover -s go/world/simlab -p 'test_*.py'
```

## Go2 vision remote

[Prepare the MuJoCo test room](go2_scene/README.md) to run a Qwen camera trial, view its 3D replay, or start per-entity Wendy runtimes. Use `--expect turn_right,stop` to check the exact remote actions or `--expect-near case2 0.85` to require the Go2 to finish within 0.85 m of the tan floor box. The trial can score both expectations together.
