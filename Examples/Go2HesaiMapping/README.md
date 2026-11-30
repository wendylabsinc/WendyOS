# Go2 Hesai PandarXT-16 Room Mapping & Reconstruction

Two WendyOS apps built on top of `jo/world-model` for Go2-only 3D room mapping and reconstruction without requiring an iPhone scan or the Go2 chin Unitree L1 LiDAR.

## Components

### 1. `go2-hesai-lidar/` (Deploys to Go2 onboard Jetson Orin)
- Decodes live **Hesai PandarXT-16** UDP packets (port `2368`) using exact factory beam calibration fetched over Hesai PTC (`TCP 9347`), single-batch vectorized 360° sweep decoding (full 10 Hz), and configurable mount yaw calibration (`HESAI_YAW_OFFSET_DEG`, default `180.0`, live-adjustable via `POST /calibrate/yaw`).
- Streams live Go2 IMU + leg odometry (`rt/sportmodestate` / `rt/lowstate`) via isolated `imu_worker.py` subprocess to gravity-level every sweep (`z = 0.0 m` planar tracking), cross-check ICP yaw/step against gyro & odometry, and decouple voxel/preview building onto a background thread (`400×400` vectorized NumPy `coarse_grid` for `<0.05 ms` scan-to-map overlap and relocalization).
- Publishes ROS 2 Domain 0 topics: `/hesai/points`, `/hesai/map`, `/hesai/odom`, `/hesai/status`, and `/tf (map -> hesai_lidar)`.
- Reads Go2's WendyOS-bridged front RGB camera (`/dev/video128` via GStreamer H.264 `decodebin`, with V4L2 fallback for USB cameras) and saves blur-free stationary RGB keyframes + `transforms.json` + `points3d.ply` to `/data/capture/`.
- Includes a **self-verifying autonomous frontier explorer** (`explorer.py` + isolated `sport_worker.py` subprocess for `unitree_sdk2py` `SportClient`), disarmed on startup, with:
  - Clearance-weighted centerline A\* and **holonomic doorway-centering passage** (`vy` wall centering, no turning next to doorframes/walls)
  - Swept-body rectangular safety corridor (`0.72 m × 0.50 m`) + automatic first-step mount-heading self-check
  - **Active backtrack-to-confirm** recovery (returns to last verified anchor and runs 2D scan-to-map relocalization if inputs disagree)
  - Log-odds dynamic obstacle clearing and wall-solidity tracking (`room_solid_ratio`)
  - Live web UI & HTTP API on port `18115`

```sh
wendy run --prefix Examples/Go2HesaiMapping/go2-hesai-lidar --device <go2-orin-host> --detach --wait-ready --restart-unless-stopped
```

### 2. `room-3dgs-reconstructor/` (Deploys to DGX Spark / Jetson AGX Thor)
- Pulls `/capture.tar.gz` from the Go2 Orin (`http://<go2-host>:18115/capture.tar.gz`) and generates:
  - Multi-view depth-buffered RGB fused point cloud (`fused_rgb.ply`)
  - Watertight colored 3D surface mesh (`room_mesh.glb`, `room_mesh.obj`)
  - Surface-aligned 3D Gaussian Splatting file (`room_splat.ply`)
- Includes `reconstruct_usdz_mac.py` to pull the Go2 capture bundle locally for macOS RealityKit Photogrammetry (`WendyDesktop -> Sites -> Reconstruct from Photos -> .usdz`) and Spark reconstruction.

```sh
wendy run --prefix Examples/Go2HesaiMapping/room-3dgs-reconstructor --device <spark-or-thor-host> --detach --wait-ready --restart-unless-stopped
```
