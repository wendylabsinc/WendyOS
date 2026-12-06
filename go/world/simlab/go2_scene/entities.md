# Run Wendy on scene entities

After [preparing the room](README.md), choose a runtime for each device in [entities.json](entities.json). The supplied configuration boots a Linux Wendy Agent on the Go2 and IP camera and Wendy Lite on the ESP32 SensorLink device. Any of the three accepts either runtime. A Lite instance emulates the XIAO ESP32-S3 board attached to that entity. The Go2 walking controller continues to run in MuJoCo.

Agent nodes require Docker and Go. Lite nodes require an ESP32-S3 UART0 Wendy Lite build, esp-emu 1.3.0, and the matching examples kit's `camera/ov2640.wasm` beside the emulator (or set `WENDY_SIM_LITE_CAMERA` to its path). Use a directory with a merged `flash.bin` and its matching `firmware.elf`, or the output of the [UART firmware builder](../../integration/xiaofirmware/build_uart.py).

```sh
src=go/world/simlab/go2_scene
export WENDY_SIM_LITE_FIRMWARE=/path/to/firmware-directory
export WENDY_SIM_ESP_EMULATOR=/path/to/esp-emu
python "$src/entities.py" --scene "$room/scene.xml" --config "$src/entities.json" --out /tmp/wendy-session
```

Leave the session running to use the printed loopback endpoints. In a second terminal, source the printed `env.sh` to build this checkout’s CLI and select the active session. From your project directory run `wendy run --device scene:go2 --detach`, substituting the entity name. Press Ctrl-C to stop all nodes, or supply `--seconds 30` for a bounded run. Each run needs a new output directory. The session writes readiness evidence, endpoints and build hashes to `session.json`.

| Runtime | Use the endpoint | Scene input |
| --- | --- | --- |
| `wendy-agent` | `go run ./go/cmd/wendy --device 127.0.0.1:PORT device logs --service mujoco-scene --tail 1 --no-follow --read-only` reads the latest pose, simulation time and frame hash. | Linux apps run in each entity’s own containerd instance. Apps with host networking can read `http://127.0.0.1:18080/frame.jpg` and `/observation.json` on that entity. |
| `wendy-lite` | `python "$src/lite_node.py" 127.0.0.1:PORT` sends a WendyCom echo over UART0. | Native ESP-IDF apps deploy over the emulated UART and reboot on the ESP32-S3. The OV2640 receives the entity’s camera frames. Use one UART client at a time. |

To try a new build, replace a runtime string with an object such as `{"runtime":"wendy-agent","binary":"build/wendy-agent"}` or `{"runtime":"wendy-lite","firmware":"build/xiao"}` and start a new session. Relative paths resolve beside the config file. Omitting `binary` builds the Agent from this checkout. A custom entity also needs the MJCF `body` and its attached `camera`. For staged device updates and rollback tests, see the [SimLab update workflow](../README.md).

The [sample app runbook](../../../../Examples/MuJoCoSceneApps/AGENTS.md) deploys and checks apps on all three devices.

Add `--remote` to the entity session or viewer to start the Go2 standing and let its deployed apps drive it. A host-network app on `scene:go2` can use the [leased teleop API](../../../simulator/go2/examples/teleop/README.md) at `http://127.0.0.1:8903/api`.

Use the same config in a vision trial by passing `--entities "$src/entities.json"` to `qwen_teleop.py`. Each action updates the device observations, and the trial writes its runtime evidence under `entities/session.json`.
