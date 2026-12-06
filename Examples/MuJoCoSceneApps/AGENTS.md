# Deploy the MuJoCo sample apps

Use this project as a starting point for an app that runs on the room's Go2, IP camera, or ESP32 SensorLink board. The default room has two Linux Wendy Agents and one Wendy Lite ESP32-S3. Use the project that matches the entity's runtime.

## Start a session

[Prepare and start the room](../../go/world/simlab/go2_scene/entities.md). On a Mac with the prepared Downloads bundle, open `Wendy MuJoCo Scene/Run entity session.command` for a headless session or `Open live scene.command` for the native viewer. Leave it running and source the exact `env.sh` it prints in a second terminal. This selects the session and builds the matching Wendy CLI from your checkout.

## Deploy and verify

Run these commands from this sample directory. Linux builds require Docker. The first ESP32 build uses the Wendy Lite ESP-IDF toolchain and may download the pinned components.

```sh
(cd linux && wendy run --device scene:go2 --detach --yes)
(cd linux && wendy run --device scene:ip-camera --detach --yes)
(cd esp32 && wendy run --device scene:esp32-sensorlink --detach --yes)
python3 check.py
```

The checker requires Python 3.11+. It matches each Linux app's reported camera hash, time and position against an observation from that entity in the active scene. It reads two increasing heartbeats from the deployed ESP32 app's console. You can also check one entity, for example `python3 check.py go2`. Stop any other ESP32 console reader before checking that board.

## Make a change

- **Linux** — Edit `linux/observer.py`. The app reads `observation.json` and `frame.jpg` from port 18080 on the entity's loopback interface. Keep the host networking entitlement. Run `python3 -m unittest discover -s linux` to check the behavior when the frame changes between reads, then redeploy and run the checker.
- **ESP32** — Edit `esp32/main/main.c`. The app initializes Wendy Core and SensorLink and prints an increasing heartbeat. Keep management on UART0 so the CLI can reconnect after reboot. Start another deployment to update the running app.
- **New apps** — Copy the applicable project directory and give it its own `appId` in `wendy.json`. Update the checker to assert an observation or console message produced by your app.

Closing the scene removes its running apps. Source the new session's environment and redeploy when starting another test.

## Drive the Go2 to the tan floor box

From the repository root, use the [prepared room and its Python environment](../../go/world/simlab/go2_scene/README.md). Start Docker and serve `qwen3-vl:4b-instruct` with local Ollama, then run the following with a new output directory.

```sh
python -m go.world.simlab.go2_scene.approach_trial --scene "$room/scene.xml" --out /tmp/go2-approach
```

The runner deploys [the approach app](approach) with `wendy run --device scene:go2` for each controller and box placement. It saves the camera frame and remote button for each decision to `index.html` in the output directory. Use `--policy scripted` to run without Ollama or `--policy qwen` to test a model change. Qwen runs on the host. The app sends it a camera frame to locate the box, then asks it to choose a button from the box’s apparent size and position. MuJoCo scores the final clearance independently and fails the trial on box contact, a moving Go2, or an unreleased remote.
