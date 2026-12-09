# Episode fixtures

Two small Wendy Data episodes of three thermal sensors, used by the tests of
the episode reader and by anyone who wants to try the Moments view without a
device:

```sh
cd Examples/ThermalWall
THERMAL_WALL_SOURCE=none THERMAL_WALL_EPISODES_DIR=tests/fixtures python3 app.py
```

Neither was written by hand. Both were recorded on a Mac by the agent's own
code, driven from a Go test: the real data manager and data service, the real
sensor bridge (`ros2sensor.Bridge`, never joined to a ROS 2 graph) and the
real sensor recorder (`sensorROS2DataAdapter`). The test mounts three paired
boards, deploys a campaign, feeds each board 32x24 grids at eight a second,
and sends the event the Thermal Wall app sends when a rule fires. The data
service triggers on that event and seals the episode. The generator is kept
beside this file as `make_fixtures_test.go.txt`, with how to run it.

The three boards differ in how their readings are placed in time, so every
kind of `/timing` message is in the fixtures:

| Topic | The board | Result |
| --- | --- | --- |
| `/sensorlink/wall_left/thermal` | stamps its readings and answers clock echoes | placed 40 ms before arrival, `two_way_echo` |
| `/sensorlink/wall_mid/thermal` | stamps its readings, answers no echoes | `one_way_arrival` |
| `/sensorlink/wall_right/thermal` | sends no time | stamped on arrival |

`wall_mid` is the sensor the event names.

## episode-from-trigger

What today's agent records. Three readings go out before the event and forty
after it; the campaign records five seconds after the trigger. Every file is
exactly as the agent sealed it. The recording starts at the trigger, so each
sensor has 40 readings, all after it, and the hot sensor warms up steadily
over the episode.

## episode-with-preroll

What an episode looks like once the agent keeps sensor readings from before
the trigger. Today's recorder cannot write those, so this fixture is put
together from two real recordings of one run:

- `manifest.json`, `events.jsonl` and the clock samples are the episode the
  data service sealed, triggered three seconds into the run.
- `ros2/ros2_sensorlink_domain-0/` (the MCAP file and `metadata.yaml`) is a
  second recording of the same messages, made by the same recorder
  (`startBag`, `record`, `Stop`), started before the first reading instead of
  at the trigger. Its messages carry their original times, 24 readings a
  sensor before the trigger and 16 after.

The story in it: a hand moves in front of `wall_mid`, a lighter is lit 0.4
seconds before the trigger, and the flame goes out 1.2 seconds after.

Two things in this fixture are therefore not what an agent would write. The
manifest still describes the shorter recording (its file sizes and checksums
for the two files under `ros2/ros2_sensorlink_domain-0/`, 15 readings a
source, and an achieved pre-roll of zero), and the clock samples start at the
trigger, so readings from before it are placed by the first sample's offset.
Whether an agent with sensor pre-roll writes clock samples from before the
trigger is not known here.
