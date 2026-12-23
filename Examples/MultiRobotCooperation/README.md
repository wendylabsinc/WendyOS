# Two Go2 robots cooperating

Open http://127.0.0.1:8906 and choose **Start cooperation**. Scout searches for
the red beacon, discovers Inspector's A2A card and sends its observed location.
Inspector approaches and verifies the beacon while Scout returns to its clear
point. **Stop** revokes the mission and pending commands. **Reset world** returns
both robots to their starts without restarting the mission.

Both robots share one MuJoCo collision world and use the pinned WendyOS Go2
walking policy, independent policy histories and actuator torques. The browser
draws measured body poses. The planner uses simulator motion-capture positions
and a synthetic beacon identified by range, field of view and ray visibility.
This example tests deterministic agent coordination, not learned recognition.

The coordinator uses production Wendy A2A discovery and durable task services
over authenticated loopback HTTP. It does not exercise Wendy Net mesh or the
Unitree ROS 2 transport. No physical device connection is opened.

## Run locally

From the repository root, prepare the pinned model and viewer dependencies:

```sh
python3 go/simulator/go2/tools/fetch_assets.py
cd Examples/DroneFormationMujoco
python3 -m drone_formation.assets
cd ../MultiRobotCooperation
uv run --python 3.11 --with-requirements requirements.txt python -m ground.server
```

In a second terminal at the repository root:

```sh
go run ./go/simulator/cooperation
```

The physics server listens on loopback 8905; the coordinator and viewer use
8906. The coordinator's `--config` accepts a JSON file for its listener,
simulator URL and durable state directory. Defaults store agent state under
`/tmp/wendy-go2-cooperation-state`. Close both processes with Ctrl-C when done.

Commands expire after 200 ms without refresh. Mission generations reject delayed
commands after Stop or reset. Each task has a bounded timeout; the development
physics server retains at most 500 tasks and then requires a restart. Navigation
keeps a clearance margin between robots, but this fixture is not a general
multi-robot navigation or hardware-readiness benchmark.

## Air Scout and ground Inspector

To run the optional outdoor drone-to-Go2 mission, prepare the same pinned assets
above, then start the air-ground server from this directory:

```sh
uv run --python 3.11 --with-requirements requirements.txt python -m air_ground.server
```

In another terminal at the repository root:

```sh
go run ./go/simulator/cooperation --config Examples/MultiRobotCooperation/air-ground.json
```

Open http://127.0.0.1:8916 and choose **Start cooperation**. Air Scout surveys the
courtyard, sends a timestamped synthetic beacon sighting to the Go2 over A2A,
and returns to its pad while the Go2 investigates. Completion requires both
confirmed inspection and acknowledged landing. Drone control uses MAVLink 2 UDP
on loopback port 14670; the simulation API uses 8915. Agent state is separate at
`/tmp/wendy-air-ground-cooperation-state`, so the two-Go2 demo can remain running.
**Stop** cancels the mission and ground motion while the drone performs landing
cleanup; wait for landing and disarm before Start or Reset. Detection uses a
synthetic downward camera cone and ray visibility, not learned image recognition.
No physical drone or robot is connected.

## Autonomous camera and LiDAR mission

The sensor mode discovers a marked red beacon from rendered RGB-D images. The
scout plans camera coverage from the admitted blueprint and returns to its
measured starting location. The Go2 acquires its pose by matching LiDAR to static
geometry, plans an approach around measured obstacles, and confirms the beacon
with its own camera. Mission planning receives no target/spawn coordinates or
simulator poses. Unknown or stale sensor data cannot authorize forward motion.
The 3D overview displays evaluation truth; the camera panel and agent cards show
sensor measurements and estimates.

Build the production Wendy Data journal helper and coordinator at the repo root:

```sh
go build -o /tmp/wendy-cooperation-record ./go/simulator/cooperation-record
go build -o /tmp/wendy-cooperation ./go/simulator/cooperation
cd Examples/MultiRobotCooperation
uv run --python 3.11 --with-requirements requirements.txt python -m air_ground.server \
  --sensor-mode --seed 10000 --port 8925 --mavlink-port 14770 \
  --record-dir "$HOME/Downloads/wendy-sensor-mission"
```

In another terminal at the repo root:

```sh
/tmp/wendy-cooperation --config Examples/MultiRobotCooperation/air-ground-sensors.json
```

Open http://127.0.0.1:8926. Start waits for fresh camera acquisition and an
unambiguous LiDAR match. Stop revokes both agents; the scout may only finish its
landing cleanup. Repeated missions require a new Start. Read-only `/api/tools`
provides camera frame/calibration URLs, `/api/pose`, `/api/map`, and `/api/sensors`.
Camera responses retain acquisition epoch and simulation timestamps.
`/api/sensors` also exposes its original acquisition stamp, run ID and epoch clock
anchor. The [spatial publisher](../../go/world/cmd/spatial-publish/README.md)
publishes these observations through a commissioned World app socket; the
[Wendy Net check](../../go/world/production/meshtransport/README.md) tests live
snapshot transfer between local simulated peers.

The local Wendy Data store durably acknowledges every record, stores actual RGB
and depth bytes, and keeps evaluation truth in a separate stream. On server
shutdown it exports `sensors.wdr` and `truth.wdr`, verifies production protobuf
records, CRC32C and reconstructed blob SHA256, and writes `verification.json`.
Simulation time is scoped by run ID and reset epoch; original host acquisition
clocks and recorder submission clocks remain distinct. This is a local recording,
not a cloud-uploaded episode. Source control must not contain these artifacts.

The detector uses the beacon's red border and white square; it is not a trained
recognizer. Fit scores and propagated covariance are not calibrated success
probabilities. The drone uses a generic simulated autopilot over real MAVLink 2
UDP, with noisy delayed GNSS/IMU telemetry; it does not run PX4 or ArduPilot.
This mode tests a known static blueprint with movable clutter, not unknown-room
SLAM or real-device readiness.

Randomized actual missions can run in four isolated workers:

```sh
python3 Examples/MultiRobotCooperation/benchmark_sensor_missions.py \
  --output "$HOME/Downloads/wendy-sensor-development" --split dev --workers 4 \
  --coordinator /tmp/wendy-cooperation
# Freeze controller/sensors/config before evaluating all 100 held-out seeds.
python3 Examples/MultiRobotCooperation/benchmark_sensor_missions.py \
  --output "$HOME/Downloads/wendy-sensor-heldout" --split heldout --workers 4 \
  --coordinator /tmp/wendy-cooperation
```

Development seeds are separate from held-out seeds 20000 through 20099. The
runner retains every attempted mission and refuses changed source or binaries
when resuming a frozen run. `--split negative --scenario absent`, `occluded`, or
`obstructed` exercises explicit failure. Reports distinguish completion,
independent inspection, landing, target error, false verification, reported robot
contacts and recording verification. A success percentage applies only to the
recorded scene distribution and sensor model.

## Robot playground

From this directory, run `uv run --python 3.11 --with-requirements requirements.txt python -m playground.server --port 8945`, then open http://127.0.0.1:8945. Add up to six Go2s or drones, select robots, and send text instructions. Adding or removing robots resets the scene. **Stop all** cancels pending instructions; airborne drones finish landing cleanup.

Click a colored landmark label to draft a navigation instruction, then press **Send task**. Robots can visit named landmarks or approach peers; drones also accept directions such as “land 1.5 metres behind Helper.” Three selected robots, including at most one drone, can form a triangle with 1.5–3 metre spacing. The controller checks measured positions and clearance, and the activity panel reports achieved distances. Ordinary drone visits return and land; relative landing and triangle tasks land at their assigned destination.

The planner uses your saved Wendy chat configuration or `PLAYGROUND_LLM_PROVIDER`, `PLAYGROUND_LLM_MODEL`, `PLAYGROUND_LLM_BASE_URL` and `PLAYGROUND_LLM_API_KEY`. Set `PLAYGROUND_PLANNER=commands` for the explicitly labelled offline commands. This local playground does not connect to physical robots or independently commission WendyNet peers.

## Ground peer awareness

Build the recording helper from the repository root with `go build -o /tmp/wendy-cooperation-record ./go/simulator/cooperation-record`. With a random `PEER_BRIDGE_TOKEN` of at least 32 characters set, run `uv run --python 3.11 --with-requirements requirements.txt python -m peer_awareness.server --port 8935 --frame-id courtyard-enu --record-dir /absolute/recordings` from this directory. The viewer shows two Go2s, LiDAR estimates and received peer poses. Controls require the token; approach tasks additionally require the current Start generation. Go2s reject item transfer because they have no grippers.

Use the [robot-position reader](../../go/world/cmd/robot-positions/README.md) to query and relay commissioned poses. The opt-in `TestLivePeerAwarenessOverAuthenticatedWendyNet` Go test accepts `WENDY_PEER_SIM_URL`, `PEER_BRIDGE_TOKEN`, and an absolute `WENDY_PEER_REPORT_DIR`; it resets this local simulator and runs a bounded peer approach over two signed WendyNet sources. Its macOS app-access and clock adapters are test fixtures; Linux process attribution is outside this check.

With the same token exported in the test terminal, run from the repository root:

```sh
WENDY_PEER_SIM_URL=http://127.0.0.1:8935 \
WENDY_PEER_REPORT_DIR="$HOME/Downloads/wendy-peer-check" \
go test ./go/world/production/agentmodule \
  -run '^TestLivePeerAwarenessOverAuthenticatedWendyNet$' -count=1 -v -timeout=4m
```

The December 6, 2026 macOS end-to-end passes used temporary RAM-backed World journals, selected through `TMPDIR`; Wendy Data recordings remained on disk. Normal-disk World journals on that host exceeded the unchanged 900 ms pose freshness limit, so the helper held and stopped. The RAM runs establish functional mesh exchange and estimated-pose rendezvous, not normal-disk performance or physical readiness. The test stops the robots when it finishes. Arrival does not establish completed help or transferred custody.

## Checks

```sh
# From this directory; requires the pinned assets above.
uv run --python 3.11 --with-requirements requirements.txt --with pytest python -m pytest -q tests
# From the repository root.
go test -race ./go/simulator/cooperation ./go/simulator/cooperation-record
```

For drones using the real MAVLink UDP interface, see
[the MAVLink swarm example](../DroneFormationMujoco/README.md#mavlink-control-on-the-local-simulator).
