# Linux digital twin

This first-party Wendy app owns the room database, scan merging, people tracks,
Go2 localization, rotation searches, route planning, movement loop and watchdogs.
macOS, iOS and the web client's Robots tab connect through the selected gateway's authenticated app transport.
They render snapshots, contribute scans and camera observations, and send user
intent. There is no fallback to a locally running robot engine.

The app serves room state and live observations on `127.0.0.1:8791` through its `http` entitlement.
Its `mcp` entitlement exposes tools on `127.0.0.1:8792/mcp`. Read `twin_snapshot` for a schema 2 catalog of paired Go2 robots and the configured G1 mapper, then pass its `instance` and `revision` to `twin_watch` for updates. Positions require live observations in a matched scan. Read `twin_describe` for a Go2 entity’s Gestures menu. Confirm an available gesture within 25 seconds and call `twin_invoke` once. Action tools return a receipt in `structuredContent.result` or a code and message in `structuredContent.error`.
The `admin` entitlement gives this trusted app access to the agent's local gRPC
socket through `WENDY_AGENT_SOCKET`. The `persist` entitlement mounts the named
`dev.wendy.digital-twin` volume at `/data`. Executables stay in the image.

Fetch each advertised `model3d` with `twin_model` using its `sha256` and byte offsets starting at zero in 384 KiB steps. A live `jointPose` contains motor angles in radians and the sample time in Unix milliseconds.

Use the read-only MCP tool `room_go2_pairings` to check a paired robot’s connection. With observations running, `room_go2_battery`, `room_go2_pose` and `room_go2_scan` provide the charge, room position and a point sample without starting a control session.

Read `GET /v1/rooms/{id}/go2/camera` for the paired Go2's latest front-camera JPEG. Its gateway receipt expires after four seconds. The preview is available while room localization is pending.

While the twin observes a Go2, Wendy Data retains its native odometry, joint and LiDAR packets. Export them with `wendy data export-stream dev.wendy.digital-twin go2-telemetry --output go2.wdr`. Each `wendy.go2.topic-chunk.v1` record identifies the robot, topic and gateway receipt time. To recover the original packet, group by `packet_id`, base64-decode `data` at each byte `offset` and verify coverage through `total_bytes`.

Record video with `wendy data record` using the gateway's camera sources. Commands, navigation decisions and earlier captures remain available as MCAP through `GET /v1/robot/captures` and `GET /v1/robot/captures/{name}`.

Export estimated camera positions with `wendy data export-stream dev.wendy.digital-twin camera-frame-positions -o positions.wdr`. Each annotation identifies its frame and room-model revision.

To record Go2 battery and verified room positions once per second, set `TWIN_GO2_ROOM_CAPTURE` at install time to a JSON object with `robot_id` (the twin's Go2 entity ID), `room_id`, `model_revision`, `room_sha256`, `campaign` and the full `campaign_revision`. This is off by default and requires an agent supporting targeted campaign events and an active recording of application data.

## Deploy

Opening Digital Twin in the macOS or iOS app automatically installs the bundled
Linux service on the selected device, starts it when stopped, and waits for its
health endpoint. When the installed version differs, macOS asks whether to
update or keep the installed version for this connection. Updates preserve the
named room-data volume. After the first in-place rescan, the volume requires a
gateway twin with frame-history support. The Apple app includes both ARM64 and
x86-64 bundles.

For standalone deployment, prepare a build context and use the Wendy CLI or MCP:

```sh
./go/apps/digital-twin/prepare.sh /tmp/wendy-digital-twin-project
wendy json validate /tmp/wendy-digital-twin-project/wendy.json
wendy run --prefix /tmp/wendy-digital-twin-project --device DEVICE --detach --wait-ready
```

The Dockerfile uses the repository's Go version and builds a static Linux binary.
The container uses root to access the agent's admin socket and the agent-created
persistent volume. No host GPU or device-node entitlement is needed. ROS producers
run in their existing robot environment and send observations to the twin API.

Open Sites on the same gateway in Wendy for macOS or iOS. On first connection,
existing local captures are copied into the Linux store, preserving IDs and
retaining the originals. Valid saved LiDAR reference maps migrate too, including
for previously migrated rooms, only when the frame and model digest match and
Linux has no references for that robot. Already present captures are not overwritten. Removed
captures stay removed. The client keeps only disposable render assets and node
calibration locally. A service outage is shown as an error, not a new empty room.

For Grounding DINO object checks, run `go/apps/go2-perception/prepare.sh /tmp/go2-perception`, then `wendy run --prefix /tmp/go2-perception --device DEVICE --detach`. The service uses SAM 3 when available and falls back to SAM 2.1 Hiera Tiny. To include SAM 3, sign in with `hf auth login` using an account approved for [Meta's checkpoint](https://huggingface.co/facebook/sam3). Install a local Ollama vision model to verify sightings.

For a room with the fixed-camera worker, read `GET /v1/rooms/{id}/localization/preview` for the scan and `localization/camera` for the camera pose. In `ml_only` display mode, a room-trained RGB model supplies position and orientation from a fresh camera frame. In `corroborated` mode, scan landmarks must also agree. People projection requires corroboration in both modes. An uncertain view returns `unverified` with a reason. The independent `localization/frame` endpoint serves the timestamped image. All reads must match the saved room revision and model digest.

Bridge reads `GET /v1/rooms/{id}/go2` to show the connected Go2's onboard camera, LiDAR and odometry status. Viewers share the sensor feed. A stationary Go2 holds its registered position while its sensors confirm it is parked. If tracking drops, the API can return the timestamped `last_known` position for that robot and room. The optional fixed-camera perception worker supplies calibrated object sightings through `GET /v1/rooms/{id}/camera-pins`. Both reads leave robot control with the operator.

## Start with a robot

A Go2 already paired with this Linux gateway can start a space without an Apple
app. Run on the gateway or use an authenticated forwarded endpoint:

```sh
python3 start_go2_room.py GO2_SERIAL
```

Use `--mcp-endpoint` to select an authenticated forwarded MCP endpoint. This creates a new room at the current odometry origin. It does not command a
journey or rotation. Opening the robot retains the existing control preparation,
which sends Stop and configures onboard avoidance. After creation, the helper
releases control; the Linux observation subscription keeps collecting the map.
Opening a new operator session replaces the old robot connection. Alignment must
be confirmed again before movement.

For G1 or a Go2 using ROS 2, source the robot's ROS environment and run:

```sh
python3 ros_contributor.py --source g1:warehouse --topic /lidar/points --frame map
```

Use the actual PointCloud2 topic and SLAM frame published by the robot. The adapter
uses the capture-time TF transform, rejects stale clouds and creates a room for
this SLAM epoch. It publishes no motion commands. Its default endpoint is the
local Linux twin. A robot on another host needs an authenticated app tunnel and
`--endpoint` pointing to that tunnel.

To add to an existing room, provide its ID and an explicit registration:

```sh
python3 ros_contributor.py --source g1:warehouse --topic /lidar/points --frame map \
  --room ROOM_UUID --room-from-ros X Y Z YAW_RADIANS
```

Coordinates are metres, right-handed and Y-up. The adapter first converts ROS
X/Y/Z to twin X/Z/-Y, then applies the supplied translation and Y-axis yaw. Start a
new room or supply a new measured registration after a SLAM/odometry reset. A
persisted map is not proof that a restarted robot still knows its position.

## Add Apple scans

Import or scan a room to establish a new space. To extend an existing robot or
Apple room, choose **Contribute model to this room** or, on a LiDAR-equipped iOS
device, **Contribute LiDAR to this room**. Enter the scan origin and heading in the
shared room. Zero is valid only when the scan already shares that coordinate
frame. The client converts its USDZ capture to measured geometry; Linux applies
the registration and merges it with other nodes' points.

Independent scans require explicit registration. G1 contributes geometry through
ROS and can use an installed mapper for attended movement through the web controls.

## State and control rules

To rescan a room, `PUT /v1/rooms/{id}/frames/{modelRevision}` with the existing room ID, the numeric `revision` from the start of the scan, and the new scan in the usual room payload. Mapping can continue during capture. A competing room edit or rescan returns HTTP 409. Read earlier scans with `GET` at the same path using an ID from `previousModelRevisions`. Each frame keeps its own coordinates and waypoints.

Attach data with `PUT /v1/rooms/{id}/attachments/{uuid}`, supplying `id`, `type`, a positive integer `version`, `source`, and an absolute URI in `contentRef`. Spatial data also supplies `frame` (`room UUID/model revision UUID`) and `units`. Use `GET` on the same path to read a reference, or on `/v1/rooms/{id}/attachments` to list references and pass `nextCursor` as `after` for the next page. Retrying an identical attachment is safe. The producer owns its content and access permissions.

Registered point contributions carry a source, monotonic sequence and model revision. Linux merges ten-centimetre voxels, up to 200,000 per room, and atomically replaces and fsyncs the room file. It saves confirmed localization references with their frame. Live people positions expire after 1.25 seconds and are cleared on restart.

Linux retains observations after a UI disconnect, but background mapping and
search status reads cannot renew the operator's motion lease. The existing
600 ms operator watchdog and agent movement expiry remain in force. After a restart,
retrying a saved chat command ID returns its recorded outcome, or `unknown` if
the outcome was never recorded. Reconnect contributors and re-establish alignment. Localization reports turn attempts separately from new viewpoints measured by odometry. With viewpoint moves enabled, Go2 searches for up to five minutes and can sidestep along a wall, back away from it, or turn at an intermediate waypoint. When only one wall direction supports a match, exploration seeks another wall within the same movement budget. Five consecutive turns without a new viewpoint end the sweep. Chat compares the live scan against eligible saved rooms. To select one capture, give its full room ID or its unique first eight characters.
When several positions fit the same room, Go2 can turn toward a wall or piece of furniture whose shape would distinguish them. Position and object searches request 10° to 60° turns at 1.0 rad/s. When a continuous turn lacks clearance, localization can request one 20° turn if a single movement command has room to brake. At a reached viewpoint, object search can turn over a small, enclosed gap beside a foot when both floor allowances are on and all four feet are planted.

Stationary chat localization uses LiDAR to match walls and visible table or countertop surfaces to the saved room. For the latest movement-assisted chat search, including its last saved checkpoint after restart, read `GET /v1/robot/localization-diagnostics?serial=SERIAL` through the authenticated twin connection to inspect the requested and measured turns, LiDAR fits, camera matches and viewpoint decisions.

Position search can cross unmeasured floor when the unobserved-floor setting is on. Object search uses its one-metre starting allowance when both floor settings are on. Go2 ignores raised returns already beneath its center at startup while they remain under its center. Other obstacles and drops still block movement. If neither walking nor turning is possible, its failure reports both reasons.

## Find an object

Calling the `robot_session` MCP tool with `{"Operation":"find","Frame":…,"Query":"toolbox","Bark":true}`
starts a mission on an aligned, ready Go2. Linux does the looking and walking:

1. If this room remembers the object, Go2 first walks back to where it was last seen.
2. At each place it checks a camera view, then turns 60 degrees, up to a full circle.
3. With nothing found, it walks to measured clear floor farthest from the places
   already searched, at most 4 m away, and repeats. It stops after six places.
4. When the object is seen, its place in the room is the nearer of the first LiDAR
   obstacle along that bearing and the point where the box's lower edge meets the
   floor. Go2 walks to 0.8 m short of it, or 1.3 m when that is blocked.
5. The location is saved with the room, and Go2 barks if asked.

Every walk and turn is the operator's own `destination` or `look` order, with the
same route checks, 30-second movement limit and 600 ms operator lease. The mission
never renews that lease, so Go2 stops when no client is rendering it. Any other
order, including `stop`, ends the mission. A mission lasts ten minutes at most.

For client-fed searches, `find-poll` returns `Find.WantsView`
when Go2 is standing still and a view is needed; the client answers with
`find-view` carrying that number and one JPEG decoded after the request. Late and
duplicate frames are refused. Web task queues decode stationary Go2 frames on the gateway. The vision model runs in the gateway's own Ollama on
loopback (`ModelPort`, default 11434). The service uses `Model` when it reports
the `vision` capability, otherwise the first installed model that does, and fails
with a download hint when there is none. The model only returns a box in the image;
it never produces motion.

`Find.State` ends as `found`, `not-found`, `stopped` or `failed`. `found` means the
camera model reported the object once; it is not re-checked after the walk. A
remembered location is a hint for the next search, never proof the object is still
there. Camera intrinsics are the built-in Go2 720p preset without distortion, and
the camera height is a constant, so floor-based distances are approximate.

Historical points and supported horizontal tiles let you select a destination.
Go2 can cross measured changes in floor height up to 5 cm, including at ramp landings. Ramp routes require measured ground across its footprint. When a hazard blocks movement, Go2 reports its measured height above or depth below the floor when available.
USDZ export remains available for captured rooms; point-only robot rooms do not
masquerade as USDZ archives.

## Verification

```sh
go test -race ./go/internal/twin/... ./go/internal/twinrobot/... ./go/macos/backend
python3 -m unittest discover -s go/apps/digital-twin -p 'test_*.py'
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./go/cmd/wendy-twin
```

Also build both Xcode schemes, `WendyDesktop` and `WendyMobile`. Hardware acceptance
must check a G1 cloud contribution, a Go2-created room, another client's live
rendering, service restart persistence, a bounded Go2 destination, and Stop on
operator or sensor loss. Local tests do not establish physical robot readiness.

## Natural-language Go2 control

Terminal `wendy chat` exposes `unitree_pairings`, `robot_status`, and
`robot_command` through the robotics MCP group. The CLI and this Linux service
both need the chat-control update. The CLI calls the twin's `robot_command` tool over the authenticated app MCP stream.

Try "connect to my Go2", "turn left 90 degrees", "turn around", or "stop".
Connect starts observations using the same preparation as the robot map. Turning
needs current robot measurements but does not require a map alignment. Turns
are limited to 180 degrees and use the existing controller in steps of at most
60 degrees, with an acknowledged stop between steps.

Localize Go2 before navigation. If asked to reposition it, choose clear floor
facing a mapped corner or doorway, then retry. Say "remember this spot as the
kitchen", then "go to the kitchen" to return. Named positions belong to the map
revision and are stored separately from object sightings. Chat does not infer
traversable coordinates from a name or image. The planner checks live route
and destination clearance. For a point on the current room's measured floor, send
`go_to` with `room_frame` from the aligned snapshot and `x_m`, `z_m` in metres.

A motion call waits at most 30 seconds and reports completion, cancellation,
failure, or replacement by a newer operator command. Interrupting the call stops
its motion; a manual map command takes precedence. Request IDs prevent retried
turns or navigation goals from executing twice during the observer session.
Stop is always executed, even when the command history is full. Reopen the robot
session after 256 retained non-stop command receipts. Restarting the service
ends active goals and clears receipts; never replay an uncertain old motion
across a service restart.

In the web client's device dashboard, open **Robots** to queue up to five Go2 destinations or object searches, add arrival barks, return to the start, and inspect task results. Camera floor clicks preview destinations; doorway crossings use a line-up point and a far-side point. Starting requires attendance and a clear route; closing or hiding the tab ends renewal, and tasks stop after three seconds without renewal.

For an installed G1 mapper, set `WENDY_G1_POSE_URL` and `WENDY_G1_MAPPER_URL` in the twin's environment. The G1 controls offer stationary position recovery, floor exclusions, camera destinations and attended fetching; after pickup handoff, monitor and stop the arm through the installed pickup controller. Optional `WENDY_G1_POSE_TOKEN_FILE` supplies its localizer token. Doorway crossings additionally require `WENDY_G1_DOORWAY_URL`, `WENDY_G1_DOORWAY_CA` and `WENDY_G1_DOORWAY_TOKEN_FILE`; the URL must use HTTPS and the CA file must trust the mapper's certificate.
