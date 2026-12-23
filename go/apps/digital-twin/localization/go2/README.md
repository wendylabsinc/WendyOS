# Go2 camera and LiDAR localization

This offline prototype estimates a Go2's floor coordinates and heading in one scanned room. It takes synchronized front RGB and body-mounted LiDAR observations. The simulator supplies ground truth only for training and scoring. The output is a read-only pose candidate.

The generator uses the Bridge scan's collision boxes and reachable floor cells, the Wendy virtual Go2's front camera at (0.40, 0, 0.04) m and LiDAR at (0.28, 0, 0.08) m relative to a level body 0.34 m above the floor. RGB uses a 60° vertical field of view. The LiDAR representation retains the −15°, 0° and +15° rings at 3° azimuth intervals. Rendering adds brightness variation, pixel noise, range noise and dropped returns. The test withholds whole 0.65 m floor tiles, including every tile in the separate 26-sample replay for the Device 14 room. The virtual attachments and rendered appearances are simulation assumptions.

## Reproduce

From the repository root, render with MuJoCo 3.3.7 and NumPy. Train with PyTorch 2.9.1, torchvision 0.24.1, ONNX and ONNX Runtime. The model uses cached ImageNet ResNet-18 weights. Supply a private output directory and the actual imported preview JSON.

```sh
python3 go/apps/digital-twin/localization/go2/render.py "$ROOM_PREVIEW" "$RUNTIME/observations.npz"
python3 go/apps/digital-twin/localization/go2/train.py "$RUNTIME/observations.npz" "$RUNTIME/model"
```

Training exports three ONNX models. The RGB model takes only a front image, the LiDAR model takes only the range rings, and the fused model takes both. The training script checks all three exports against their PyTorch predictions on the held-out test and replay samples.

## Score a recorded observation

```sh
python3 go/apps/digital-twin/localization/go2/predict.py "$RUNTIME/model" front.jpg cloud.npy capture.json
```

The adapter accepts a rectified 16:9 front image with the training field of view and an N×3 NumPy cloud in metres in LiDAR-local forward, left, up axes. Physical inputs require the corresponding camera intrinsics and sensor-to-body transforms. A different mount or field of view requires a matching training profile. Provide the room's `frame` and `room_sha256` from the report, `source` (`simulation` or `physical_replay`), `lidar_axes` (`["forward","left","up"]`), and `rgb_timestamp_s` and `lidar_timestamp_s` on a common clock in capture.json. The adapter rejects pairs more than 50 ms apart. This prototype has no control or mapper publication interface. Physical qualification requires ground-truthed onboard recordings from this room and tests for sensor loss and pose ambiguity before using its output for navigation.

## Compare the sensors

The recorded-pair adapter reports both independent poses and their XY distance and shortest heading difference. The two estimates agree when the distance is at most 0.30 m and the heading difference is at most 10°. These are the existing evaluation tolerances. The ground-truth check uses the same limits for each model individually. The agreement calculation takes only the two sensor estimates.

## Check physical camera frames against a captured room

Run the offline appearance validator with two or more captures from a stationary Go2, the imported room preview and its matching USDZ. It needs Python with NumPy, OpenCV, SciPy and a C++14 compiler. Supply the camera's optical height above the floor in metres. The optional `--lens` flag takes nine Brown-Conrady lens values for the 1280×720 front camera.

```sh
python3 go/apps/digital-twin/localization/go2/appearance.py \
  "$ROOM_PREVIEW" "$ROOM_USDZ" "$FRAME_ONE" "$FRAME_TWO" --camera-height 0.365
```

The validator renders the captured color splats across the room, refines distinct candidate places, and checks whether the images agree. Its JSON reports the body and camera positions in the scan's Z-up display frame and the heading in degrees counterclockwise from +X. The height is supplied by the caller. The comparison costs measure image mismatch. A candidate is display-only and its physical error remains unmeasured.
