# Unitree G1 virtual robot

For reference-conditioned can pick-and-place policy training, see the
[G1 training example](../../../Examples/G1Training/README.md). It uses its own
recorded models, Dex3 hands and CUDA learner.

The `g1` simulator profile runs a free-floating, 29-joint Unitree G1 in MuJoCo
inside a WendyOS VM. Joint torques, contacts, and the pinned Unitree RL Lab
velocity policy produce locomotion. The sandbox supports browser control and
ROS 2 applications running in the same VM.

## Start from the CLI

Use a CLI and agent built from this branch. From the repository root, with
Docker running:

```sh
make -C go build-cli build-agent-linux-arm64
./go/bin/wendy vm create my-g1 --profile g1 --nightly
./go/bin/wendy vm start my-g1 --detach
./go/bin/wendy --device vm:my-g1 device update --binary go/bin/wendy-agent-linux-arm64
./go/bin/wendy vm robot start my-g1
./go/bin/wendy vm robot open my-g1
```

The first start builds the runtime and downloads hash-verified model, policy,
and Unitree ROS interface sources. The profile requests four CPUs and 4 GiB of memory.
`vm robot status my-g1 --json` reports the verified `sandbox_url`; its host port
can differ between VMs.

The agent update above installs this branch's virtual-robot support into the
nightly VM. To repeat it after rebuilding the agent:

```sh
make -C go build-agent-linux-arm64
./go/bin/wendy --device vm:my-g1 device update --binary go/bin/wendy-agent-linux-arm64
./go/bin/wendy vm robot start my-g1
```

For an existing ordinary VM, use
`./go/bin/wendy vm robot configure my-vm --profile g1`. An existing robot profile
cannot be replaced by this command. Use `vm robot update my-g1` to apply a newer
G1 runtime from a rebuilt CLI. Go2 and G1 retain separate source pins and app IDs.

## ROS applications

Creating and opening the simulator works from any directory. `wendy run`
deploys an application and must be run from that application's project
directory, containing its build inputs (for example, a Dockerfile) and
`wendy.json`. The repository root and the training-source example are not
ready-to-deploy ROS applications.

Deploy a ROS 2 Humble application with `wendy run --device vm:my-g1`, using the
branch-built CLI.
The managed profile uses CycloneDDS, domain zero, and guest loopback networking.
A fresh driving publisher receives control automatically on its first valid
Twist or native `SetVelocity` request. This replaces the previous app or browser
owner. SDK discovery queries do not acquire control; the request that acquires
control is acknowledged without applying motion, and the next request can drive.
Standalone runtimes still require **Grant control** in the sandbox.

The learned policy initiates reliably around 0.3 m/s. Small commands from rest
and turning in place track weakly; use forward walking with yaw for a turn.
No command amplification or artificial root movement is applied.

Supported inputs are `/cmd_vel` (`geometry_msgs/msg/Twist`), the pinned G1
`LocoClient` velocity/FSM subset on `/api/sport/request`, and PR-mode
`unitree_hg/msg/LowCmd` on `/lowcmd`. G1 native messages have 35 motor slots,
with 29 physical joints in Unitree motor order. They use the HG wire layout and
CRC, which differ from Go2.

Outputs include native HG motor/IMU state, standard IMU and joint states,
odometry, transforms, a five-ring lidar point cloud and horizontal scan, RGB
camera images and calibration, plus separate ground-truth pose and reset epoch.
The browser has an orbitable 3D scene and the robot's sensor camera.

High-level commands expire after 200 ms; low-level commands expire after 40 ms
and enter damping. Continuously publish motion commands. Reset and pause revoke
control and require restarting the command publisher after resuming or resetting.
A continuing or previously replaced publisher cannot reclaim control automatically.
This prevents queued or continuing commands from controlling a reset robot.

## Localization data capture

Set `G1_DATA_CAPTURE_DIR` to a new writable directory to record up to 120
paired 320×180 JPEG exposures, LiDAR clouds, geometry and ground-truth labels
from the running simulator. `/api/status` reports `data_capture`. Capture is
opt-in, samples at most twice per wall second, and stops at 64 MiB. These are
additional ideal synthetic exposures, independent of ROS sensor fault settings.
Simulation nanoseconds are scoped by run and reset epoch; host acquisition
timestamps are separate. Ground truth stays under `labels`, outside model inputs.

For an asset-free sensor-rig capture and a verified Wendy Data journal/export,
run from the repository root with the simulator's Python requirements installed:

```sh
PYTHONPATH=go/simulator/g1 python3 -m g1_sim.data_capture --output /tmp/localization-capture --frames 30
go run ./go/simulator/g1/tools/capture-ingest --input /tmp/localization-capture --store /tmp/localization-store --export /tmp/localization.wdr
```

The importer refuses incomplete or corrupt captures and preserves sample times
and stable record IDs on retries. `--store` exercises a local Wendy Data journal;
inside an entitled Linux app, use `--socket "$WENDY_DATA_STREAM_DIR/samples.sock"`
instead, with a durable `application/json` stream named `samples` and schema
`wendy.sim-localization.v1`. Each sample/map must fit 128 KiB; oversized geometry
fails explicitly. This is bounded sampled-image capture, not bulk video transport.

For existing ROS recordings, `tools/inspect_localization_bag.py BAG.db3`, with
`rosbags` installed, reports actual message counts, capture/receipt timestamps
and nearest ground-truth offsets. Record the discovered ROS source IDs through
`wendy data record --device <simulator> --source <source-id>` and retrieve them
with `wendy data download`. ROS camera and LiDAR exposures are asynchronous.

For the small LiDAR–geometry scorer, install `torch==2.15.0` alongside the
simulator requirements and run these commands from `go/simulator/g1`:

```sh
python3 tools/lidar_scorer.py generate --output /tmp/scorer-data
python3 tools/lidar_scorer.py train --dataset /tmp/scorer-data --output /tmp/scorer-model
python3 tools/lidar_scorer.py evaluate --dataset /tmp/scorer-data --model /tmp/scorer-model --output /tmp/scorer-report.json
python3 tools/lidar_scorer.py export-capture --dataset /tmp/scorer-data --split train --output /tmp/scorer-capture
```

The 4,481-parameter scorer ranks a fixed map-wide candidate bank in the synthetic
test room. Spatially separated training, validation, calibration and test sets
measure success within 30 cm and 10 degrees against a validation-selected
geometric baseline. `predict --model DIR --map-bank FILE --scan FILE` accepts
360 float32 ranges in a `.npy` file, in the bank's beam order, with zero for
missing returns. Its confidence applies only to the simulated calibration
distribution. Import `export-capture` output with `capture-ingest` above.

To compare camera fusion with LiDAR on paired desk/can changes and an unseen
second room, run from `go/simulator/g1`:

```sh
python3 tools/camera_dataset.py --output /tmp/camera-data
python3 tools/camera_scorer.py train --dataset /tmp/camera-data --output /tmp/camera-model
python3 tools/camera_scorer.py evaluate --dataset /tmp/camera-data --model /tmp/camera-model --output /tmp/camera-report.json
```

Training uses the unchanged first room; testing pairs identical stationary poses
across 5/15/30 cm desk movements, one/five cans and combined changes in both
rooms. Camera fusion uses known-appearance reference renders. Reports separate
unseen-room accuracy, confidence failures and whether small objects were visible.
Build the native snapshot comparator from the repository root with
`go build -o /tmp/native-scorer ./go/simulator/g1/tools/native-scorer`, then use
`tools/native_scorer_eval.py --dataset /tmp/camera-data --binary /tmp/native-scorer --output /tmp/native-report.json`.
Native replay reports provisional registration and tracker-confirmed poses
separately; it does not exercise temporal tracking or robot control.
`tools/camera_capture_export.py --dataset /tmp/camera-data --split train --output /tmp/camera-capture`
exports lossless camera pixels, measured LiDAR, calibration and original timestamps
for the same Wendy Data `capture-ingest` workflow.
`tools/camera_scorer_benchmark.py --dataset /tmp/camera-data --model /tmp/camera-model --output /tmp/camera-timing.json`
measures CPU time and elapsed latency including candidate search and image comparisons.

For camera-only localization, run `tools/camera_only_scorer.py train --dataset /tmp/camera-data --output /tmp/camera-only-model`, then `tools/camera_only_scorer.py evaluate --dataset /tmp/camera-data --model /tmp/camera-only-model --output /tmp/camera-only-report.json` with Python. Both candidate search and scoring use images from a known room with reference appearance; this gateway experiment is not ESP32 firmware.

Both camera trainers accept `--hidden 256 128 64` and `--epochs 300` to choose model size and training duration. The selected model remains separate from `last.pt`, which retains the last optimizer and random-generator state.

For imported room evaluation, add `usd-core==26.11` and use the sibling bridge
checkout's site importer, or pass its `site_project.py` path with `--importer`:

```sh
python3 tools/camera_external_dataset.py --site /path/room.wendysite --output /tmp/external-data
python3 tools/camera_external_eval.py --training-dataset /tmp/camera-data --dataset /tmp/external-data --model /tmp/camera-model --output /tmp/external-report.json
```

Repeat `--site` for multiple rooms; add `--distinct-rooms` only when their physical
identities are known to differ. The frozen model sees synthetic captures of
imported room approximations, with neutral colors instead of original camera footage.

## Background measured mapping

The passive mapper builds a provisional room from measured LiDAR and odometry,
then recognizes accepted rooms using structural scan alignment. Acceptance needs
eight independent viewpoints and enough confirmed structure. Localization anchors
stay fixed while newly observed structure can accumulate. Furniture voxels require
three separated viewpoints before becoming occupied or free; missing returns and
occluded space do not erase objects. A recognized revisit atomically reconciles
up to 32 buffered measured observations; older source history remains archived. The prototype compares up to eight
accepted rooms; additional rooms remain provisional.

The managed app enables mapping when Wendy Data supplies
`WENDY_DATA_STREAM_DIR`, storing maps under `/var/lib/g1-mapping` and sending
observations, localization results and revision events to its durable `mapping`
stream (`wendy.background-map.v1`). A local durable outbox retries stable record
IDs with their original acquisition times. Revision history also replays after a
restart. Set `G1_BACKGROUND_MAP_DIR` to an empty string to disable mapping, or to
a writable directory to select its map/outbox storage.

For a host run, install the simulator requirements and assets as described under
Local development, then run from the repository root:

```sh
go build -o /tmp/mapping-record ./go/simulator/g1/tools/mapping-record
env -u WENDY_DATA_STREAM_DIR \
  G1_BACKGROUND_MAP_DIR=/tmp/g1-background-maps \
  G1_MAPPING_RECORDER=/tmp/mapping-record \
  G1_MAPPING_RECORD_STORE=/tmp/g1-mapping-journal \
  PYTHONPATH=go/simulator/g1 python3 -m g1_sim.server
```

`GET /api/mapping` returns the map, timestamped pose, geometric matching evidence,
recording health and storage limits; `/api/status` also reports background mapping.
For a scripted, asset-free sensor replay through the same mapper and Wendy Data
recorder, use a new output directory:

```sh
python3 go/simulator/g1/tools/background_mapping_demo.py --recorder /tmp/mapping-record --output /tmp/background-map-demo
```

Storage is bounded. Managed stream retention is 15 minutes or 512 MiB; the host
journal defaults to 64 MiB. The runtime outbox holds at most 128 records/16 MiB.
The map database has a 256 MiB budget, 50,000 occupied cells, 20,000 pending
cells and 10,000 immutable revision events; its transient SQLite rollback journal
uses additional space. The 100,000-entry capture retry cache evicts its oldest
entries without deleting revision history; older replays are rejected by clock
ordering. Hard map limits and recorder backpressure report blocked/error status
instead of silently truncating evidence. These limits require storage management
for long-running captures; the managed stream is not a permanent raw-data archive.

This mapper assumes planar motion and a stable floor estimate. It maintains
measured voxel geometry, not semantic table identities or a rewritten CAD model.
Camera frames are recorded as evidence; image fusion and online model retraining
are not part of this mapping path. The demo uses synthetic sensor poses and
odometry. The mapper issues no motion commands, and this workflow neither deploys
to physical hardware nor establishes physical readiness.

## Fidelity and limits

This is a documented development profile, with an open locomotion policy and
virtual camera/lidar mounts. It does not reproduce Unitree firmware or factory
calibration. Arms participate in the 29-joint policy. Arm, audio, trajectory,
and factory posture services are not emulated. The implemented native services
return explicit errors for unsupported command IDs. Native low-level control
requires the application to stabilize the humanoid.

Both visual settings retain the pinned mesh topology. `balanced` disables
expensive camera rendering effects. The browser renders its own orbit view.
Sensor timestamps retain their actual wall-clock capture time; paused physics
produces no fresh observations. Odometry has documented integration bias and
covariance; `/simulation/ground_truth` contains exact simulation pose.

See [compatibility.json](compatibility.json) for exact topics, command IDs,
motor layout, rates, and declared limitations, and [UPSTREAM.md](UPSTREAM.md)
for the immutable source revisions, licenses, and policy observation mapping.
The [validation reports](validation/README.md) record the 76 Linux checks,
independent SDK acceptance, and measured ROS motion and sensor rates in a VM.

## Local development

```sh
cd go/simulator/g1
python3 -m venv .venv
.venv/bin/pip install -r requirements-dev.txt
.venv/bin/python tools/fetch_assets.py
.venv/bin/python -m pytest tests
.venv/bin/python -m g1_sim.server
```

The local server binds `127.0.0.1:8890`. It needs a working OpenGL backend for
the camera. The managed Linux image uses OSMesa. For the reproducible ROS image:

```sh
docker build -t wendy-g1-managed:dev .
```
