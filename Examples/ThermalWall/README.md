# Thermal Wall

A live wall of thermal sensors with alert rules, shown in a browser. It is the
visible demo of two Wendy products working together:

- **Wendy Net** delivers thermal sensors on small boards to a main WendyOS
  device, where each sensor arrives as a Robot Operating System 2 (ROS 2) topic.
- **Wendy Data** records an episode when something happens: a rule on the wall
  fires, the app emits an event, and an armed campaign triggers on that event.

```text
paired boards --Wendy Net--> agent --ROS 2 topics--> Thermal Wall --event--> campaign --> episode
                                                          |
                                                          +--> pop-up and alert log (mock delivery)
```

A second view, **Moments**, replays a recorded episode on the same wall: all
sensors on one timeline around the trigger.

Cameras that Wendy Net delivers, such as the camera of a paired board, show
in the same wall, beside the thermal sensors.

The event is the currency. The app's rule engine produces one event per
firing; the pop-up in the dashboard and the campaign's trigger both hang off
that event. The campaign itself only captures: it has no thresholds and does
not look at temperatures.

## What the dashboard shows

One screen, meant for a projector. The header gives the mode (Live ROS 2 or
Simulated), how many sensors are online, and the colour scale: automatic over
the whole wall, or a fixed range you type. All temperatures are in degrees
Celsius.

Each sensor is a tile: its name (click it to rename; an empty name restores
the default), the thermal grid drawn with a dark-to-bright heat colour map, a
ring on the hottest pixel, and the minimum, average and maximum. A tile says
"no data for N s" when its sensor goes quiet, and gets a red border while one
of its rules is firing.

Rules are written in the dashboard and read as sentences, for example "If the
maximum of Camera 4 is above 30.0 °C for 5 s, alert Dana". A rule watches one
sensor or any sensor; the maximum, average or minimum; above or below a
threshold; for a hold time in seconds, which may be zero. It fires once when
its condition has held for the hold time and rearms when the condition stops
being true. A sensor that is stale or has an unsupported format never fires a
rule and never rearms one.

When a rule fires, a pop-up appears and stays until it is acknowledged or 20
seconds pass, and the alert log gets an entry with the time, the rule, the
sensor, the measured value, the recipient, the delivery ("mock: nothing was
sent") and what became of the Wendy Data event.

A camera is a tile of the same kind, after the sensors: its name (click to
rename), the live picture, refreshed about twice a second, the frames it
delivers each second, the age of the picture, and the same "no data for N s"
state when it goes quiet. The header counts sensors and cameras separately.
Rules are about temperatures: a camera cannot be chosen in one.

Rules and the names of sensors and cameras are kept in a small file and
survive restarts. The alert log is kept in memory and starts empty after a
restart.

The header switches between **Live**, the wall described above, and
**Moments**, the replay of recorded episodes described further down.

## Try it on a laptop (simulated sensors)

Python 3.9 or newer, standard library only. Nothing to install.

```sh
cd Examples/ThermalWall
THERMAL_WALL_SOURCE=sim PORT=18090 python3 app.py
```

Open <http://127.0.0.1:18090>. The badge says **Simulated**. Six simulated
sensors show slowly moving warm spots, and one of them heats to about 37 °C
for a few seconds every 40 seconds while the others stay below 30 °C. Add the
rule "If the maximum of any sensor is above 30 °C for 2 s, alert Dana" and the
pop-up follows within the minute. On a laptop there is no Wendy Data socket,
so the alert reads "Wendy Data not available".

One simulated camera sits in the wall as well, tagged "simulated", so the
layout with cameras can be rehearsed. It has no picture file behind it: the
app reports simulated frames at five a second, and the page draws the picture
itself on a canvas, a dim room with a lamp that swings. Simulated mode never
opens a real camera.

The whole flow can be rehearsed this way. Each time a rule fires, the app
keeps the simulator's frames from five seconds before to five seconds after
as a moment. It appears under **Moments**, and in the alert log as "Replay
this moment", and is labelled "simulated moment, not a Wendy Data episode".
Simulated moments are kept in memory, the last ten.

To show it from another machine or a phone, add `HOST=0.0.0.0`. Rules and
names go to `state/` beside `app.py` (ignored by Git).

## Deploy to a device

```sh
cd Examples/ThermalWall
wendy run --device <selector> --detach
```

Then open `http://<device>:18090`. The image is built from `ros:humble` by
`build.stagefile.yaml`.

Pair the thermal boards with the device if they are not paired yet (see
`wendy device pair`, the SensorLink tab; `--name` sets the pairing's name).
The agent publishes each sensor of a paired board on
`/sensorlink/<source>/<channel>`, where `<source>` is the pairing's name, and
the wall shows it as "<source> · <channel>" until you rename it (any topic of
three parts is named by its last two; any other keeps its path). After the app
starts, the topics can take about 20 seconds to appear.

What `wendy.json` asks for:

| Entry | Why |
| --- | --- |
| `frameworks.ros2` (domain 42, `rmw_fastrtps_cpp`, `humble`) | Makes this a ROS 2 app. The agent injects `ROS_DOMAIN_ID` and `RMW_IMPLEMENTATION` and joins the app's domain to publish sensor topics into it. |
| `sensor-read` | Without it the agent does not publish paired boards' sensors to the app. |
| `camera` (`"format": "native"`, `"stamp": "time"`, no allowlist) | Gives the app a video node for every camera, carrying the camera's own frames, each stamped with its capture time. |
| `episode-write` | Gives the app the Wendy Data socket it sends the event on. |
| `network` (host) and `http` (18090) | Serves the dashboard on the device's network. |
| `persist` (mounted at `/data`) | Keeps `thermal-wall.json`, the rules and names, across restarts. |

Every ROS 2 app on the host network shares one network, and the agent
publishes sensor topics into a network only while every ROS 2 app in it holds
`sensor-read`. Another ROS 2 app without the entitlement keeps the topics from
the wall.

If the dashboard shows "Live sensor data is unavailable", the app could not
start ROS 2 and says why. It never switches to simulated data on its own.

An empty wall says what the ROS 2 graph holds, in one line under "Waiting for
thermal sensors": either no topics from anyone else (nothing is publishing
where the app can see it: check that the boards are paired and that every
ROS 2 app on the host network holds `sensor-read`), or topics of which none
is a thermal sensor. The app's log (`wendy device logs`) has the detail. It
states the middleware, domain and discovery scope the app started with, and
every time the set of topics changes it lists each topic and what was done
with it:

```text
ROS 2 source starting: middleware rmw_fastrtps_cpp, domain 42, discovery this device only (ROS_LOCALHOST_ONLY 1, ROS_AUTOMATIC_DISCOVERY_RANGE LOCALHOST), distro humble
ROS 2 graph: 6 topics from other participants (domain 42, rmw_fastrtps_cpp, this device only): 3 taken as sensors, 3 ignored; this app's own besides: 2
  sensor  /sensorlink/porch_board/thermal (sensor_msgs/msg/Image)
  ignored /sensorlink/porch_board/thermal/timing (diagnostic_msgs/msg/DiagnosticArray): not a sensor type
```

`GET /api/state` carries the same in `graph`: `topics` (topics other
participants show), `sensors` (how many the app subscribed), `read_at` (when
the graph was last read), and the `domain`, `middleware` and `localhost_only`
the app runs with.

## How sensors are found and decoded

Sensors are found by message type, never by topic name. Every few seconds the
app reads the ROS 2 graph and subscribes to every topic of type
`sensor_msgs/msg/Image` or `sensor_msgs/msg/Temperature` that has a publisher.
A topic that loses its publisher loses its tile. There are no sensor names,
counts or topic names in the code.

What an image's pixels mean is decided by one table, `decode.py`, keyed by the
image's encoding:

| Encoding | Meaning |
| --- | --- |
| `16SC1` | Signed 16-bit pixels, degrees Celsius times 50. This is how the agent publishes a thermal grid (`go/internal/agent/ros2sensor/message.go`). |
| `32FC1` | 32-bit float pixels, degrees Celsius as they are. |
| anything else | Not decoded. The tile says "unsupported format <encoding>" and shows no numbers. |

A `sensor_msgs/msg/Temperature` message is one value in degrees Celsius and
gets a tile with that value. A colour picture (`rgb8`, `bgr8`, `rgba8`,
`bgra8`), such as a rendered preview, is not a temperature source: its topic
is left out when the same sensor also has another topic, and shown as an
unsupported format when it is on its own.

## Cameras

On the device the app reads a camera the way any app does: through its own
camera node. With the `camera` entitlement the agent gives the app one Video
for Linux (V4L2) node for each camera, at the camera's own device path. With
`"format": "native"` a node carries the camera's own frames, and for the
camera of a paired board those are whole JPEG pictures (pixel format `MJPG`).

Cameras are found like sensors, by what they are and not by name. Every few
seconds the app lists the video nodes it has and opens each new one. It keeps
the nodes that are capture devices delivering `MJPG` and says in its log, once
for each node, which it skipped and why (`skipped: not a capture device`,
`skipped: pixel format YUYV, not MJPG`). A skipped node is looked at again
every ten seconds, in case it is made anew in another format. A camera's
name is the card name its node reports, until you give it another.

Each camera is read in its own thread, and only its latest picture is kept:

- The picture is cut at its own end. A node may report a frame's size as the
  buffer's maximum instead of the picture's length, so the end is found by
  walking the JPEG's markers, and failing that at the last end marker in the
  buffer.
- The capture time is the buffer's time stamp. A stamp on the device's
  monotonic clock is turned into wall-clock time; one that lands in the
  future or more than an hour back is not believed, and the time the picture
  arrived is shown instead (the tile's tooltip says which).
- A camera with no picture for a few seconds is stale and says "no data for
  N s". A read error is shown on the tile and logged once; the node is
  opened again every two seconds. A node that disappears takes its tile with
  it, and gets it back when it returns.

The page asks for a camera's picture at most twice a second, never before the
previous one has loaded, only when there is a new one, and not at all while
Moments is open or the page is hidden. That keeps a slow tunnel usable.

`THERMAL_WALL_CAMERAS=off` leaves cameras off the wall.

Cameras are live only for now. Moments replays the thermal sensors of an
episode; a camera recorded in the same episode is not shown there, and the
campaign file the dashboard writes holds no camera source.

## Record an episode with Wendy Data

A campaign has to name the thermal topics, and their names depend on how the
boards were paired. The dashboard knows them, so it writes the file: in the
Rules panel, **Campaign file** asks how many seconds to keep before and after
the trigger (five and five by default) and downloads a `campaign.yaml` with
one `ros2:` source for every temperature sensor on the wall at that moment and
the app's event as the trigger. The same file comes from
`GET /api/campaign.yaml?buffer=5&after=5`. Deploy it, which also arms it:

```sh
wendy data campaign deploy campaign.yaml --device <selector>
wendy data campaign inspect thermal-wall-alerts --device <selector>
```

The `campaign.yaml` in this directory is the same campaign with a placeholder
source, kept as documentation of its parts.

Now let a rule fire (warm a sensor, or lower a threshold). Then:

```sh
wendy --json data episodes --device <selector>
wendy data inspect <episode-id> --device <selector>
wendy data download <episode-id> --output ./thermal-episode --device <selector>
```

What to expect in the episode:

- The trigger is the event `thermal_alert`; the manifest gives it as the
  reason `event:thermal_alert`.
- `events.jsonl` holds the app's event records, with the attributes
  `sensor_id`, `sensor_name`, `metric`, `value`, `threshold` and `rule_id`.
  The campaign's buffer covers application records, so events from before
  the trigger are included.
- The thermal topics are in one recording, `ros2/<key>/<key>_0.mcap`, with
  each reading stamped with the time it was taken and a `/timing` topic
  beside each sensor that says how well that time is known.
- Seconds before the trigger: an agent with sensor pre-roll starts the
  recording with up to `capture.buffer` of readings from before the trigger.
  An older agent starts it at the trigger; the manifest lists every source
  with the pre-roll it achieved.
- In the dashboard, the alert that started the episode reads "accepted
  (buffered)": the agent took the event while no episode was open. Alerts that
  fire while the episode is open read "accepted (recorded in the open
  episode)" and do not start a second episode.

Episodes stay on the device (`upload.when: manual`) until downloaded.

## Moments: replay a recorded episode

An app on a device cannot read episodes; there is an entitlement to write
into them and none to read them. So the replay runs on a laptop next to the
device, with the same app:

```sh
# on the device: the live wall, as above
wendy run --device <selector> --detach

# on the laptop: no live source, only replay
cd Examples/ThermalWall
THERMAL_WALL_SOURCE=none THERMAL_WALL_DEVICE=<selector> python3 app.py
```

Open <http://127.0.0.1:18090>. With `THERMAL_WALL_SOURCE=none` the page opens
on Moments, and the Live view says that no live source is configured.

With `THERMAL_WALL_DEVICE` set, a background thread asks the device for its
episodes every 20 seconds and downloads the new ones that hold a ROS 2 source
into `episodes/` beside `app.py` (or `THERMAL_WALL_EPISODES_DIR`). It runs
exactly these two commands, with the `wendy` CLI of the laptop:

```sh
wendy --json data episodes --device <selector>
wendy --json data download <episode-id> --output <dir>/<episode-id> --non-interactive --device <selector>
```

When that fails (the device is offline, the CLI is missing, a download
breaks), the Moments list says so in one line and keeps working with what it
has. Without `THERMAL_WALL_DEVICE` nothing is fetched: put episode
directories into the episodes directory yourself with `wendy data download`.
To try the view with no device at all, point it at the two recorded fixtures:
`THERMAL_WALL_SOURCE=none THERMAL_WALL_EPISODES_DIR=tests/fixtures python3 app.py`.

What you see:

- **The list**, newest first: when the moment was triggered, by which
  campaign and why, how many sensors it holds and how many seconds before and
  after the trigger.
- **The replay**: the same tiles as the live wall, driven by a timeline. Each
  tile shows the reading that was current at the playhead, the latest one
  taken at or before it; a sensor with no reading yet at that time says so
  rather than showing a later one. The tile of the sensor whose rule fired is
  marked TRIGGER (from the event's attributes).
- **The timeline**: a scrubber from the earliest reading to the latest, the
  trigger marked at zero and the part before it hatched. Play and pause,
  speed (0.25x to 2x), previous and next reading, and a jump to the trigger.
  On the keyboard: Space plays and pauses, the arrow keys step from reading
  to reading, Home and End go to the ends. The time reads as seconds from the
  trigger, such as "-2.4 s".
- **The chart** under the scrubber: each sensor's maximum over the moment, so
  a flame shows as a spike you can click to.
- **Timing**, one line a tile, from the sensor's `/timing` topic: "placed by
  clock echo, within ±1.0 ms" for a board whose clock the agent measures with
  echoes, "placed by arrival estimate" for a board that stamps its readings
  but answers no echoes, "stamped on arrival" for a board that sends no time.
  A sensor without a `/timing` topic gets no line.

All sensors share one timeline because every reading is placed at the time it
was taken, which the agent moved from the board's clock onto the device's
clock, and not at the time it arrived. That wall-clock time becomes seconds
from the trigger through the clock samples recorded beside the episode.

Seconds before the trigger need an agent with sensor pre-roll. An episode
from an older agent starts at the trigger, and the replay says: "This episode
starts at the trigger: the device's agent kept no buffer for these sensors."

A long episode is cut for the browser to the readings nearest the trigger
(1,200 grids over all sensors), and the replay says so when it did.

## Configuration

All settings are environment variables; none is required.

| Variable | Default | Meaning |
| --- | --- | --- |
| `THERMAL_WALL_SOURCE` | `ros2` | `ros2` for live sensors, `sim` for simulated ones, `none` for a laptop that only replays moments. |
| `PORT` | `18090` | Port of the dashboard. Keep it equal to the `http` entitlement. |
| `HOST` | `127.0.0.1` | Address to listen on. The image sets `0.0.0.0`. |
| `THERMAL_WALL_EVENT` | `thermal_alert` | Name of the Wendy Data event. Keep it equal to the campaign's trigger. |
| `THERMAL_WALL_STATE_DIR` | `state/` beside `app.py` | Directory of `thermal-wall.json`. The image sets `/data`, the persistent volume. |
| `THERMAL_WALL_STALE_SECONDS` | `3` | A sensor without a reading for this long is stale. |
| `THERMAL_WALL_RESCAN_SECONDS` | `3` | How often the ROS 2 graph is read again. |
| `THERMAL_WALL_SIM_SENSORS` | `6` | Number of simulated sensors. |
| `THERMAL_WALL_SIM_HOT_PERIOD` | `40` | Seconds between the hot spells of the simulated hot sensor. |
| `THERMAL_WALL_CAMERAS` | `on` | `off` leaves cameras off the wall. In simulated mode `on` means one simulated camera. |
| `THERMAL_WALL_SIM_MOMENT_SECONDS` | `5` | Seconds a simulated moment keeps before and after a fired rule. |
| `THERMAL_WALL_EPISODES_DIR` | `episodes/` beside `app.py` | Directory of downloaded episode directories, read by Moments. |
| `THERMAL_WALL_DEVICE` | not set | Device selector. When set, new episodes of that device are fetched into the episodes directory. |
| `THERMAL_WALL_FETCH_SECONDS` | `20` | How often the device is asked for its episodes. |
| `THERMAL_WALL_WENDY_CLI` | `wendy` | The `wendy` command the fetcher runs. |
| `THERMAL_WALL_CAMPAIGN` | `thermal-wall-alerts` | Name of the campaign in the generated campaign file. |
| `WENDY_DATA_SOCKET` | `/run/wendy/data/data.sock` | Set by the agent for an app with `episode-write`. |

## The API

The page polls one endpoint about three times a second; the rest are the
edits it makes. Bodies and answers are JavaScript Object Notation (JSON). Bad
input is answered with status 400 and a plain text message.

| Request | Does |
| --- | --- |
| `GET /api/state` | Everything the page needs: mode, any source error, sensors with their grids, cameras without their pictures, rules, the latest alerts. |
| `GET /api/cameras/<id>/frame.jpg` | The latest picture of a camera, as the camera made it. `Cache-Control: no-store`; the capture time, in Unix seconds, is in the `X-Capture-Time` header. A simulated camera has no picture: the answer is 404 with a plain message, and the page does not ask. |
| `PUT /api/sensors/name` | Body `{"id", "name"}`. Names a sensor or a camera; an empty name clears it. |
| `POST /api/rules` | Body: `sensor` (a sensor id, or `"*"` for any sensor), `metric` (`max`, `average`, `min`), `comparison` (`above`, `below`), `threshold`, `hold_seconds`, `recipient`, optional `enabled`. |
| `PUT /api/rules/<id>` | Replaces a rule; same body. |
| `DELETE /api/rules/<id>` | Deletes a rule. |
| `POST /api/alerts/<id>/ack` | Acknowledges an alert. |
| `GET /api/moments` | The moments: id, trigger time, campaign, trigger reason, seconds before and after the trigger, sensors, whether it is an episode or simulated, any problem with it in words, and the fetcher's status line. |
| `GET /api/moments/<id>` | One moment for replay. Per sensor: name, the times its readings were taken relative to the trigger, the grids in degrees Celsius, minimum, average and maximum of each reading, and the timing facts. Says when it was capped. |
| `GET /api/campaign.yaml?buffer=5&after=5` | A campaign file for the sensors on the wall now (YAML, not JSON). |

## Files

| File | Holds |
| --- | --- |
| `app.py` | Wiring, the API, alerts, the Wendy Data event. |
| `sources/ros2.py`, `sources/sim.py` | Where readings come from. `rclpy` is imported only inside the ROS 2 source, when it starts. |
| `sources/camera.py` | The cameras beside the sensors: finds the video nodes, reads them with `ioctl` and `mmap`, keeps each camera's latest picture. Also the simulated camera, which has no picture. |
| `decode.py` | The decode table. The only sensor-specific code. |
| `sensors.py` | Per-sensor state, default names, staleness. |
| `rules.py` | Rule validation, wording and the firing engine. |
| `store.py` | The rules and names file. |
| `wendydata.py` | The Wendy Data socket client, copied from `../WendyDataModelApp`. |
| `static/index.html` | The whole dashboard: no external assets, works without internet. |
| `moments.py` | Moments for replay: episodes from a directory, simulated moments, the replay payload and its cap. |
| `episodes.py` | Reads an episode directory: manifest, events, the recording, and the conversion of each reading's time to seconds from the trigger. |
| `mcapfile.py`, `cdr.py` | Readers for what the agent records: MCAP with uncompressed chunks, and the three ROS 2 messages in it. Standard library only. |
| `fetcher.py` | Fetches a device's episodes with the `wendy` CLI. |
| `campaign.py` | Writes the campaign file for the sensors on the wall. |
| `campaign.yaml` | The campaign with a placeholder source, as documentation. |
| `tests/fixtures/` | Two recorded episodes; its README says how they were made. |

## Tests

From the repository root, standard library only:

```sh
python3 -m unittest discover -s Examples/ThermalWall/tests
```

They cover the decode table, default names, the rule engine, the API's input
validation, the event sent to Wendy Data, topic selection and message
conversion for ROS 2 (with stand-in message objects, no `rclpy` needed), the
simulator and the store. For Moments they cover the MCAP reader, the decoding
of the recorded messages, the conversion of reading times to seconds from the
trigger (including readings before it), the moments API, the fetcher (with a
stand-in for the CLI) and the campaign file. The episode tests run on two
episodes recorded by the agent's own code, in `tests/fixtures/`. For cameras
they cover which nodes are kept, where a picture ends, the capture time, the
states a camera goes through (with a stand-in for the video node) and the
camera API.

## What is mock or unverified

- **The camera reader has not read a real node.** It was written on a machine
  without V4L2. Its `ioctl` numbers and structure layouts are those a probe
  used against such nodes on a device (64-bit Linux), and everything around
  them is tested with a stand-in for the node; opening, streaming and reading
  a node on a device is untested. Also unconfirmed: which clock the agent
  stamps a `"stamp": "time"` buffer with. The reader takes a small value as
  the monotonic clock and a value the size of a Unix time as wall-clock time.
- **The `camera` entitlement's `format` and `stamp` keys need a current CLI.**
  The branch's own configuration check accepts them; a `wendy` CLI from
  before those keys warns that they are unknown.
- **Alert delivery is a mock.** Nothing is sent to the recipient. The alert
  exists as a pop-up, a log entry in the dashboard and a log line of the app.
  Real Wendy notifications are a separate interface this demo does not use
  (see `../WendyNotify` and `../ThermalNotify`).
- **The live ROS 2 source has run against the agent's sensor bridge, not
  against a device.** The image was built from the Dockerfile `wendy build`
  generates from `build.stagefile.yaml` and run in a container beside the
  agent's own bridge code (`go/internal/agent/ros2sensor` on
  `go/internal/rtps`), driven with made-up frames: same network namespace,
  loopback only, domain 42, separate `/dev/shm`, the environment the agent
  sets for an app. The wall showed the grids and the scalar with the right
  numbers, a rule fired, and a closed channel lost its tile. Not covered: an
  agent on a device entering the app's network namespace, a real board's
  frames, and the agent's check of who holds `sensor-read`.
- **Sensors published by another app are a different case.** A second
  ROS 2 app on Fast DDS in its own container shares the device's network but
  not `/dev/shm`, where Fast DDS passes samples between two nodes of one
  host: the wall then finds the topics and their tiles stay at "no data".
  An app on another ROS 2 release than this image's (`humble`) may not be
  found at all when both are limited to the device. The agent's bridge has
  neither problem. Both were seen with two containers; neither is handled.
- **No campaign has been deployed.** The file the dashboard writes and the
  static `campaign.yaml` parse and validate with the agent's campaign parser;
  neither has been deployed to a device.
- **Moments has not replayed an episode downloaded from a device.** The two
  fixtures were recorded on a development machine by the agent's own data
  service, sensor bridge and recorder, not by a device with real boards, and
  were not fetched with `wendy data download`.
- **Readings from before the trigger are tested on an assembled fixture.**
  The agent that keeps sensor pre-roll was not available. The fixture with
  pre-trigger readings is the agent's recorder started early; see
  `tests/fixtures/README.md` for what in it differs from a real episode.
- **The fetcher has not talked to a device.** Its commands were read from the
  CLI's help and source and it is tested against a stand-in for the CLI. It
  downloads only episodes whose listed sources include a ROS 2 source, of at
  most 500 MB, the newest twenty.
- **A compressed recording is not read.** The agent's sensor recorder writes
  uncompressed MCAP. A recording with compressed chunks, as a rosbag2
  recorder can write, is reported as "unsupported compression" and skipped.
