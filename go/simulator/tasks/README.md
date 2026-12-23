# Robot task simulator

Install `requirements-dev.txt` in a Python 3.11 or 3.12 environment. Add `usd-core==26.11` to import RoomPlan archives. The workbench runs Go2/G1 navigation, camera localization comparisons, doorway trials, loose-can tasks, Dex3 pickup scoring and ROS episode recording.

Import a room and prepare a separate Go2 build directory:

```sh
python go/simulator/tasks/site_project.py room.wendysite /tmp/task-room --profile go2
python go/simulator/tasks/stage.py go2 /tmp/go2-tasks --room /tmp/task-room
```

Use `--profile g1` and `stage.py g1` for G1; provide the pinned pickup assets with `--expert` and `--robot`. `stage.py dex3` also accepts `--runtime`. Stage output includes hashes of the native code it compiles and the simulator adapters.

Run the fixed reliability campaign against explicitly selected workbench endpoints:

```sh
python go/simulator/tasks/reliability_batch.py --output /tmp/task-results --urls http://127.0.0.1:8894
```

The campaign keeps failed, missing and interrupted cases in its results. `doorway_benchmark.py --help`, `camera_comparison.py --help` and `replay_observations.py --help` describe the focused comparisons and replay commands.

For passive G1 localization, run `g1_site_localization.py --preview ROOM_PREVIEW_JSON --lidar MAPPER_WEBSOCKET --auto-reverify`. Its loopback HTTP service exposes `/pose`, `/auto-calibrate`, `/doors` and `/floor-colors`. Optional `--camera-observations FILE` reads a JSON array containing `calibration`, `frame_id`, `source_received_at`, `raw_data_url` and `camera_name`; calibration uses `wendy.site-camera-pose.v1`, and stale or mismatched room observations are ignored.

`robot_skills.py list` shows pinned manipulation releases. `robot_skills.py check SKILL --source CHECKOUT` verifies assembly; `install SKILL --source CHECKOUT --device HOST.local` installs the catalogued version stopped, after verifying the exact robot. Replacing an older stopped version requires `--replace-version VERSION`.

Run local contracts with `PYTHONPATH=go/simulator/tasks:go/simulator/g1:go/simulator/go2 python -m pytest go/simulator/tasks`. Set `GO2_SIM_ROOT` and `GO2_TEST_ASSETS` to enable physical simulation checks, or `WENDY_TASK_ROOM_FIXTURES` for the optional office survey fixtures. `upstream.json` records the Bridge revision and original source hashes for the port.
