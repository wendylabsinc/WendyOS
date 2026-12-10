# Go2 MuJoCo test room

From the repository root, create a Python 3.12 environment and build the room in a new directory. The build verifies the Go2 meshes and walking policy against the [simulator asset manifest](../../../simulator/go2/assets.lock.json).

```sh
python3.12 -m venv /tmp/wendy-go2-env
. /tmp/wendy-go2-env/bin/activate
room=/tmp/wendy-go2-room
src=go/world/simlab/go2_scene
python -m pip install -r "$src/requirements.txt"
python "$src/prepare.py" --out "$room"
"$src/view.sh" --scene "$room/scene.xml"
```

In the viewer, press **0** to orbit or **1**, **2**, or **3** for the Go2, IP camera, or SensorLink view. Press **P** to pause or **R** to restart. For an offline build, pass `--assets` to `prepare.py` with a directory populated by the Go2 asset fetcher.

To run the [device runtimes](entities.md) in this viewer, use `"$src/view.sh" --scene "$room/scene.xml" --entities "$src/entities.json" --out /tmp/wendy-view-session`. The viewer publishes each device's camera and pose five times per simulated second. Closing the viewer stops the nodes.

Record the walking route and export it to a browser replay.

```sh
python "$src/capture.py" --scene "$room/scene.xml"
python go/world/simlab/go2_scene/replay/build.py --scene "$room/scene.xml" --out /tmp/replay.html
```

With Ollama serving `qwen3-vl:4b-instruct` locally, test the remote against the same scene.

```sh
python go/world/simlab/qwen_teleop.py --scene "$room/scene.xml" --goal 'Turn once toward the tan floor box. Take three forward pulses and stop.' --expect-near case2 2.65 --max-actions 6
```

The trial checks the Go2's final clearance from the tan box in metres. Use `--list-targets` to see other named objects. For the repeatable 0.85 m approach and retreat tests, run `WENDY_SIM_GO2_SCENE="$room/scene.xml" python -m unittest discover -s go/world/simlab -p test_qwen_teleop.py`.

To score a controller deployed with `wendy run` in both box placements, run the [Go2 approach sample](../../../../Examples/MuJoCoSceneApps/AGENTS.md#drive-the-go2-to-the-tan-floor-box).

## Go2 lidar survey

Prepare a room with `--door-width 1.15` to survey a measured doorway. Replay the noisy lidar sweeps and drifting odometry with Go to export a 3D surface cloud (`surfaces.ply`) and a lidar-height occupancy grid (`map.json`, omitted cells are unknown).

```sh
python "$src/survey.py" --scene "$room/scene.xml" --out /tmp/go2-survey
python "$src/reconstruct.py" /tmp/go2-survey/survey.npz --out /tmp/go2-map
python "$src/score_survey.py" --scene "$room/scene.xml" --recording /tmp/go2-survey --map /tmp/go2-map
```

## Camera perception trials

The default segmenter requires access to [Meta's SAM 3 checkpoint](https://huggingface.co/facebook/sam3). After installing the perception dependencies, run `hf auth login` with an approved account before the first trial.

Pass `--layout-seed 23` to `prepare.py` to reproduce a different arrangement of the bench, floor and rack boxes.

Capture synchronized RGB-D and camera poses from both cameras. Pass `--truth` for instance labels and `--sensor-seed 7` to record 50 Hz simulated odometry and 5 Hz noisy LiDAR in `sensors.npz`.

```sh
python "$src/perception_capture.py" --scene "$room/scene.xml" --truth --out /tmp/room-capture
python -m pip install -r "$src/requirements-perception.txt"
python -m go.world.simlab.go2_scene.perception_trial --capture /tmp/room-capture --out /tmp/box-trial --label box
python -m go.world.simlab.go2_scene.perception_score --trial /tmp/box-trial
```

The trial saves masks and `observations.json` with frame references and last sightings. A 3D observation gives a point on the visible surface and uses `uncertainty_m` for the spread of its depth samples. The scorer compares predictions against the seven cases and shelf boxes. Use the same capture to compare models. `--detector` and `--segmenter` select compatible checkpoints. For another architecture, pass `--model-factory module:callable`; the [detector and segmenter interfaces](perception_models.py) can be implemented independently.

Replay a perception trial into a persistent 10 cm voxel map with `python -m go.world.simlab.go2_scene.spatial_memory --capture /tmp/room-capture --trial /tmp/box-trial --database /tmp/room.sqlite`. The SQLite `objects` table holds last-seen positions, colors, detector scores and clearance state, and `sightings` retains the frame evidence.

Run `python -m go.world.simlab.go2_scene.live_memory --scene "$room/scene.xml" --out /tmp/live-room --label box` to query `room.sqlite` as the Go2 cameras publish frames. Repeat the command with the same output directory to resume.

To apply a localization update, run `python -m go.world.simlab.go2_scene.memory_correction --database /tmp/live-room/room.sqlite --room ROOM --epoch EPOCH --revision 1 --poses poses.json`. Use the identifiers from the database's `room` table and supply a JSON object mapping frame IDs to corrected 4×4 optical-to-world matrices in metres.

### Moving-camera benchmark

The shelf trial compares exact pose and dense depth, odometry and dense depth, and odometry and noisy LiDAR using one set of saved masks. With the scene and perception dependencies installed, run from the repository root:

```sh
python "$src/perception_scenario.py" --scene "$room/scene.xml" --scenario revisit --truth --sensor-seed 19 --out /tmp/shelf-capture
python -m go.world.simlab.go2_scene.perception_trial --capture /tmp/shelf-capture --label box --out /tmp/shelf-masks
python -m go.world.simlab.go2_scene.perception_benchmark --capture /tmp/shelf-capture --baseline /tmp/shelf-masks --pose-dropout 7.85 8.65 --out /tmp/shelf-results
```

`summary.json` reports placement coverage and error during turns, identity on return, the effect of a 50 ms clock offset, and the LiDAR localization revision applied to each stored sighting. Select `--scenario relocation` with fresh output directories to move the third box while the Go2 faces away.

## Record a room and revisit a remembered box

With the [entity runtimes](entities.md), camera perception dependencies, and local Ollama model `qwen3-vl:4b-instruct` ready, run the following from the repository root with a fresh output directory.

```sh
python -m go.world.simlab.go2_scene.memory_mission --scene "$room/scene.xml" --out /tmp/go2-memory-mission
```

Open `index.html` to inspect the two-camera survey, LiDAR reconstruction, recalled object, and deployed Go2's return trip. With FFmpeg installed the directory also contains `mission.mp4`. The survey uses simulated sensors. The robot revisits the original room after the reconstructed LiDAR scene confirms an occupied cell at the remembered box.
