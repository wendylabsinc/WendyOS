# Go2 Hesai PandarXT-16 Room Mapping & Reconstruction

Two WendyOS apps built on top of `jo/world-model` for Go2-only 3D room mapping and reconstruction without requiring an iPhone scan or the Go2 chin Unitree L1 LiDAR.

## Components

### 1. `go2-hesai-lidar/` (Deploys to Go2 onboard Jetson Orin)
- Decodes live **Hesai PandarXT-16** UDP packets (port `2368`) using exact factory beam calibration fetched over Hesai PTC (`TCP 9347`).
- Dedicated non-blocking UDP sweep collector + real-time **KISS-ICP** 3D LiDAR SLAM with physical motion-jump rejection and stationary deadband.
- Publishes ROS 2 Domain 0 topics: `/hesai/points`, `/hesai/map`, `/hesai/odom`, `/hesai/status`, and `/tf (map -> hesai_lidar)`.
- Reads Go2's WendyOS-bridged front RGB camera (`/dev/video128` via GStreamer H.264 `decodebin`, with V4L2 fallback for USB cameras) and saves blur-free stationary RGB keyframes + `transforms.json` + `points3d.ply` to `/data/capture/`.
- Includes a safe **Hesai-driven autonomous frontier explorer** (`explorer.py` + isolated `sport_worker.py` subprocess for `unitree_sdk2py` `SportClient`), disarmed on startup, with 10 Hz Hesai safety braking and live web UI on port `8899`.

```sh
wendy run --prefix Examples/Go2HesaiMapping/go2-hesai-lidar --device <go2-orin-host> --detach --wait-ready --restart-unless-stopped
```

### 2. `room-3dgs-reconstructor/` (Deploys to DGX Spark / Jetson AGX Thor)
- Pulls `/capture.tar.gz` from the Go2 Orin (`http://<go2-host>:8899/capture.tar.gz`) and generates:
  - Multi-view depth-buffered RGB fused point cloud (`fused_rgb.ply`)
  - Watertight colored 3D surface mesh (`room_mesh.glb`, `room_mesh.obj`)
  - Surface-aligned 3D Gaussian Splatting file (`room_splat.ply`)
- Includes `reconstruct_usdz_mac.py` to pull the Go2 capture bundle locally for macOS RealityKit Photogrammetry (`WendyDesktop -> Sites -> Reconstruct from Photos -> .usdz`) and Spark reconstruction.

```sh
wendy run --prefix Examples/Go2HesaiMapping/room-3dgs-reconstructor --device <spark-or-thor-host> --detach --wait-ready --restart-unless-stopped
```
