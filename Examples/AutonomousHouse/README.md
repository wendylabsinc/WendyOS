# Autonomous house

Run a local model against a MuJoCo house with an air conditioner, lights, solar telemetry, a dishwasher, a delivery robot and a vacuum. The dashboard shows requests, measured outcomes, recorded observations and generated apps. The helper's `deliver` task handles navigation, pickup and placement. Navigation uses a known floor plan; grasping and cleaning are task models. Appliances and robot actions are simulated.

## Run locally

Install Go, uv and Ollama. Start Ollama and download the model, then run from the repository root:

```sh
ollama pull qwen3:4b-instruct
sh Examples/AutonomousHouse/demo.sh
```

Open http://127.0.0.1:8956. In the 3D view, drag to orbit, scroll or pinch to zoom, and right-drag to pan; Cutaway lowers walls, and Reset view restores the camera. `HOUSE_MODEL` and `HOUSE_MODEL_URL` select another tool-calling model and API root. Pass an absolute directory to `demo.sh` to retain state elsewhere. Stop revokes robot commands; Reset restores the house and waits for another request.

Ask to deliver the cup, clean a room, change an appliance, train a temperature model, or write a live energy dashboard. Generated apps receive read-only house state. JavaScript smoke checks run before saving an app, but do not validate its visual layout. Local previews save a deployable project without starting its container.

With PyTorch, NumPy, Pillow and MuJoCo installed, run `python Examples/AutonomousHouse/train_camera.py --output /tmp/house-camera` to train and evaluate camera localization on separate spatial tiles. Set `HOUSE_CAMERA_MODEL=/tmp/house-camera/runtime` when running `demo.sh` or `prepare.sh` to show RGB feeds, provisional camera poses and held-out results; this estimates x/y/heading in the known simulated house at a fixed calibrated height and field of view, and withholds uncertain or stale poses.

Add `--site '/path/Room.wendysite'` with `usd-core==26.11` installed to train on rendered views of your room scan and open that scan in the dashboard. The archive and its visual landmarks stay in the model bundle; the rendered tests do not establish live-camera accuracy or connect the scan's appliances and robots.

Set `HOUSE_LIVE_CAMERA` to a gateway camera name or stable ID to use live input, then select **Train on this device** to learn landmark matching with captured Gaussian RGB when it improves validation. Reports and models persist under `/data/camera-training`; poses require geometric validation and frames at most 10 seconds old, and **Show unconfirmed candidate** displays ambiguous positions in orange.

For a paired camera that supplies native MJPEG, set `HOUSE_NATIVE_CAMERA_ID` to the same camera’s exact stable ID. Place the camera entitlement before `build` in the House manifest and set `"format": "native"`, `"stamp": "time"`, and the camera ID in `allowlist`. House reads one shared camera node. The geometric matcher decodes the original JPEG, and `GET /api/vision/frame` serves the same bytes with their SHA-256 digest and gateway timestamp. The legacy vision snapshot continues to include a small preview.

Live matching uses full-resolution tiles plus coarse features. Use **Build on this device** for up to 2,048 wall-mounted Gaussian reference candidates plus open-floor views, with ALIKED/LightGlue matching; **Calibrate this lens** saves a measured lens after checkerboard validation. Without calibration, a source-matched `/data/camera-lens.json` supplies the nominal field of view.

## Run on a Jetson

The container targets ARM64 JetPack 7 / CUDA 13. It starts Ollama and BuildKit, uses `admin` to manage generated apps, and uses `build` to build them. Generated apps receive neither entitlement. The default 4B model has a 6 GiB container memory limit; first inference can take several minutes to warm CUDA kernels.

With Docker and the Wendy CLI installed:

```sh
sh Examples/AutonomousHouse/prepare.sh /tmp/wendy-house-device
wendy run --device DEVICE --prefix /tmp/wendy-house-device --builder docker --detach --yes
wendy cloud tunnel 18956:8956 --device DEVICE_NAME
```

Open http://127.0.0.1:18956 through the tunnel after the first model download finishes. The UI binds to device loopback; a direct LAN TCP readiness probe cannot reach it. Ask Wendy to write **and deploy** an app to build its container and verify the served source. Source, models and learning reports persist in `/data`; observations and training records use the app's Wendy Data streams.

`HOUSE_PEERS` accepts a path to the Wendy agent peer configuration. Only peers declaring a simulated embodiment are admitted; they must implement this house's skill commands and share its simulator generation. The bundled helper and vacuum use authenticated local A2A services. Physical robots and cross-device Wendy Net routing require a configured adapter and are not exercised by the default scene.
