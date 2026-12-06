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

## Checks

```sh
# From this directory; requires the pinned assets above.
uv run --python 3.11 --with-requirements requirements.txt --with pytest python -m pytest -q tests
# From the repository root.
go test -race ./go/simulator/cooperation
```

For drones using the real MAVLink UDP interface, see
[the MAVLink swarm example](../DroneFormationMujoco/README.md#mavlink-control-on-the-local-simulator).
