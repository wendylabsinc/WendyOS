#!/usr/bin/env python3
"""WendyOS ROS 2 Hesai PandarXT-16 driver + real-time KISS-ICP 3D SLAM + RGB keyframe capture.

Architecture for rock-solid 10 Hz real-time SLAM on Go2 Jetson Orin:
  - Dedicated non-blocking UDP thread collects complete 360-degree Hesai XT-16 sweeps
    (drops incomplete sweeps so KISS-ICP never sees partial wedges).
  - Main SLAM loop runs KISS-ICP on filtered ~8k-point sweeps (<15 ms/frame),
    with physical motion-jump rejection and stationary deadband to prevent drift.
  - Broadcasts /tf (map -> hesai_lidar), /hesai/points, /hesai/map, /hesai/odom.
  - Captures blur-free RGB keyframes from /dev/video128 (GStreamer H.264) or USB V4L2.
  - Drives safe autonomous Hesai frontier exploration (explorer.py, disarmed on boot).
"""
import glob
import io
import json
import math
import os
import shutil
import socket
import struct
import tarfile
import threading
import time
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import cv2
import numpy as np
import rclpy
from geometry_msgs.msg import TransformStamped
from kiss_icp.config import KISSConfig
from kiss_icp.kiss_icp import KissICP
from nav_msgs.msg import Odometry
from rclpy.node import Node
from rclpy.qos import DurabilityPolicy, HistoryPolicy, QoSProfile, ReliabilityPolicy
from sensor_msgs.msg import PointCloud2, PointField
from std_msgs.msg import String
from tf2_ros import TransformBroadcaster

from explorer import FrontierExplorer

HESAI_IP = os.environ.get("HESAI_IP", "192.168.123.20")
HESAI_PTC_PORT = int(os.environ.get("HESAI_PTC_PORT", "9347"))
HESAI_UDP_PORT = int(os.environ.get("HESAI_UDP_PORT", "2368"))
HESAI_FRAME_ID = os.environ.get("HESAI_FRAME_ID", "hesai_lidar")
MAP_FRAME_ID = os.environ.get("HESAI_MAP_FRAME", "map")
HESAI_TOPIC = os.environ.get("HESAI_TOPIC", "/hesai/points")
HTTP_PORT = int(os.environ.get("HTTP_PORT", "8899"))
DATA_DIR = Path(os.environ.get("DATA_DIR", "/data"))
TWIN_ENDPOINT_INIT = os.environ.get("TWIN_ENDPOINT", "").strip()

VOXEL_SIZE_M = 0.06
MAX_MAP_VOXELS = 120_000
KEYFRAME_DIST_M = 0.30
KEYFRAME_YAW_DEG = 15.0
MAX_SLAM_STEP_M = 0.45       # Reject physically impossible >4.5 m/s single-scan teleport
MAX_SLAM_STEP_DEG = 40.0     # Reject physically impossible >400 deg/s single-scan spin
STATIONARY_DIST_M = 0.015    # Deadband for stationary jitter
STATIONARY_YAW_DEG = 1.0

POINT_FIELDS_XYZI = [
    PointField(name="x", offset=0, datatype=PointField.FLOAT32, count=1),
    PointField(name="y", offset=4, datatype=PointField.FLOAT32, count=1),
    PointField(name="z", offset=8, datatype=PointField.FLOAT32, count=1),
    PointField(name="intensity", offset=12, datatype=PointField.FLOAT32, count=1),
]


def rot_to_quat(R: np.ndarray) -> tuple[float, float, float, float]:
    tr = float(R[0, 0] + R[1, 1] + R[2, 2])
    if tr > 0.0:
        s = math.sqrt(tr + 1.0) * 2.0
        qw = 0.25 * s
        qx = (R[2, 1] - R[1, 2]) / s
        qy = (R[0, 2] - R[2, 0]) / s
        qz = (R[1, 0] - R[0, 1]) / s
    elif R[0, 0] > R[1, 1] and R[0, 0] > R[2, 2]:
        s = math.sqrt(1.0 + R[0, 0] - R[1, 1] - R[2, 2]) * 2.0
        qw = (R[2, 1] - R[1, 2]) / s
        qx = 0.25 * s
        qy = (R[0, 1] + R[1, 0]) / s
        qz = (R[0, 2] + R[2, 0]) / s
    elif R[1, 1] > R[2, 2]:
        s = math.sqrt(1.0 + R[1, 1] - R[0, 0] - R[2, 2]) * 2.0
        qw = (R[0, 2] - R[2, 0]) / s
        qx = (R[0, 1] + R[1, 0]) / s
        qy = 0.25 * s
        qz = (R[1, 2] + R[2, 1]) / s
    else:
        s = math.sqrt(1.0 + R[2, 2] - R[0, 0] - R[1, 1]) * 2.0
        qw = (R[1, 0] - R[0, 1]) / s
        qx = (R[0, 2] + R[2, 0]) / s
        qy = (R[1, 2] + R[2, 1]) / s
        qz = 0.25 * s
    norm = math.sqrt(qx * qx + qy * qy + qz * qz + qw * qw) or 1.0
    return qx / norm, qy / norm, qz / norm, qw / norm


def rot_to_yaw(R: np.ndarray) -> float:
    return math.atan2(float(R[1, 0]), float(R[0, 0]))


def fetch_xt16_calibration(ip: str, port: int) -> tuple[np.ndarray, np.ndarray, str]:
    try:
        with socket.create_connection((ip, port), timeout=3.0) as s:
            s.sendall(struct.pack(">BBBBI", 0x47, 0x74, 0x05, 0x00, 0))
            hdr = b""
            while len(hdr) < 8:
                chunk = s.recv(8 - len(hdr))
                if not chunk:
                    raise RuntimeError("PTC header EOF")
                hdr += chunk
            h0, h1, _, rcode, length = struct.unpack(">BBBBI", hdr)
            if h0 != 0x47 or h1 != 0x74 or rcode != 0:
                raise RuntimeError(f"PTC error rc={rcode}")
            raw = b""
            while len(raw) < length:
                chunk = s.recv(length - len(raw))
                if not chunk:
                    raise RuntimeError("PTC body EOF")
                raw += chunk
        if len(raw) >= 16 + 16 * 8 and raw[0] == 0xEE and raw[1] == 0xFF and raw[5] == 16:
            elevs = np.array(struct.unpack_from("<16i", raw, 16), dtype=np.float32) / 100.0
            azims = np.array(struct.unpack_from("<16i", raw, 16 + 64), dtype=np.float32) / 100.0
            return elevs, azims, "ptc_factory_binary"
        text = raw.decode("utf-8", errors="ignore")
        elev_list, azim_list = [], []
        for line in text.splitlines():
            parts = [p.strip() for p in line.split(",")]
            if len(parts) >= 3 and parts[0].isdigit():
                elev_list.append(float(parts[1]))
                azim_list.append(float(parts[2]))
        if len(elev_list) == 16:
            return np.array(elev_list, dtype=np.float32), np.array(azim_list, dtype=np.float32), "ptc_factory_csv"
    except Exception as exc:
        print(f"[hesai] PTC calibration fallback ({exc}); using nominal XT-16 angles", flush=True)
    elevs = np.array([15.0 - 2.0 * i for i in range(16)], dtype=np.float32)
    azims = np.zeros(16, dtype=np.float32)
    return elevs, azims, "nominal_xt16"


class UdpSweepCollector:
    """Dedicated non-blocking UDP thread that assembles complete 360-degree sweeps."""

    def __init__(self, port: int, elevs: np.ndarray, azims: np.ndarray):
        self.port = port
        self.cos_el = np.cos(np.deg2rad(elevs)).astype(np.float32)
        self.sin_el = np.sin(np.deg2rad(elevs)).astype(np.float32)
        self.az_off_deg = azims.astype(np.float32)

        self.packets_rx = 0
        self.sweeps_dropped = 0
        self._lock = threading.Lock()
        self._ready = threading.Event()
        self._latest: tuple[np.ndarray, int, float] | None = None
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def _decode_packet(self, pkt: bytes) -> tuple[np.ndarray | None, float, float, int]:
        if len(pkt) < 32 or pkt[0] != 0xEE or pkt[1] != 0xFF:
            return None, -1.0, -1.0, 0
        laser_num, block_num, _, dis_unit_mm, _, _ = struct.unpack_from("<BBBBBB", pkt, 6)
        if laser_num != 16 or block_num == 0:
            return None, -1.0, -1.0, 0
        block_size = 2 + laser_num * 4
        body_end = 12 + block_num * block_size
        if len(pkt) < body_end + 13:
            return None, -1.0, -1.0, 0
        rpm = struct.unpack_from("<H", pkt, body_end + 11)[0]

        raw = np.frombuffer(pkt, dtype=np.uint8, count=block_num * block_size, offset=12).reshape(block_num, block_size)
        az_u16 = raw[:, 0].astype(np.uint16) | (raw[:, 1].astype(np.uint16) << 8)
        az_deg = az_u16.astype(np.float32) * 0.01

        # Dual-return XT-16 repeats each azimuth in pairs of blocks (return 1 & return 2);
        # keep even blocks (strongest/last return) for crisp, non-duplicated geometry.
        if block_num == 8 and abs(float(az_deg[0]) - float(az_deg[1])) < 0.05:
            raw = raw[0::2]
            az_deg = az_deg[0::2]
            block_num = raw.shape[0]

        ch = raw[:, 2:].reshape(block_num, laser_num, 4)
        dist_u16 = ch[:, :, 0].astype(np.uint16) | (ch[:, :, 1].astype(np.uint16) << 8)
        refl = ch[:, :, 2].astype(np.float32)
        r = dist_u16.astype(np.float32) * (dis_unit_mm / 1000.0)

        valid = (r >= 0.42) & (r <= 40.0)
        if not np.any(valid):
            return None, float(az_deg[0]), float(az_deg[-1]), rpm

        az_rad = np.deg2rad(az_deg[:, None] + self.az_off_deg[None, :])
        cos_el = self.cos_el[None, :]
        sin_el = self.sin_el[None, :]
        hx = r * cos_el * np.sin(az_rad)
        hy = r * cos_el * np.cos(az_rad)
        hz = r * sin_el
        # REP-103: x forward, y left, z up
        out = np.empty((int(np.count_nonzero(valid)), 4), dtype=np.float32)
        out[:, 0] = hy[valid]
        out[:, 1] = -hx[valid]
        out[:, 2] = hz[valid]
        out[:, 3] = refl[valid]
        return out, float(az_deg[0]), float(az_deg[-1]), rpm

    def _run(self):
        sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 8 * 1024 * 1024)
        sock.bind(("0.0.0.0", self.port))
        sock.settimeout(0.2)

        chunks: list[np.ndarray] = []
        pkt_in_sweep = 0
        prev_az = -1.0
        last_rpm = 0

        try:
            while not self._stop.is_set():
                try:
                    pkt, _ = sock.recvfrom(4096)
                except socket.timeout:
                    continue
                self.packets_rx += 1
                pts, az_first, az_last, rpm = self._decode_packet(pkt)
                if rpm > 0:
                    last_rpm = rpm
                wrapped = (prev_az > 300.0 and az_last < 60.0) or (az_first > 300.0 and az_last < 60.0)
                if wrapped:
                    if chunks and pkt_in_sweep >= 100:
                        sweep = np.concatenate(chunks, axis=0)
                        with self._lock:
                            if self._latest is not None:
                                self.sweeps_dropped += 1
                            self._latest = (sweep, last_rpm, time.monotonic())
                        self._ready.set()
                    chunks.clear()
                    pkt_in_sweep = 0
                if pts is not None:
                    chunks.append(pts)
                pkt_in_sweep += 1
                if az_last >= 0.0:
                    prev_az = az_last
                if pkt_in_sweep > 1500:
                    chunks.clear()
                    pkt_in_sweep = 0
        finally:
            sock.close()

    def pop(self, timeout: float = 0.25) -> tuple[np.ndarray, int, float] | None:
        if not self._ready.wait(timeout):
            return None
        with self._lock:
            item = self._latest
            self._latest = None
            self._ready.clear()
            return item

    def stop(self):
        self._stop.set()


class CameraGrabber:
    """Continuously reads the latest frame from Wendy-entitled /dev/video*."""

    def __init__(self):
        self.lock = threading.Lock()
        self.online = False
        self.device = ""
        self.frame_bgr: np.ndarray | None = None
        self.frame_jpeg: bytes | None = None
        self.frame_time = 0.0
        self.width = 0
        self.height = 0
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def _pick_device(self) -> tuple[cv2.VideoCapture | None, str]:
        paths = sorted(glob.glob("/dev/video*"), key=lambda p: int(p.replace("/dev/video", "")) if p.replace("/dev/video", "").isdigit() else 9999)
        ordered = [p for p in paths if p == "/dev/video128"] + [p for p in paths if p != "/dev/video128"]
        for p in ordered:
            pipeline = (
                f"v4l2src device={p} ! decodebin ! videoconvert ! "
                "video/x-raw,format=BGR ! appsink max-buffers=1 drop=true sync=false"
            )
            cap = cv2.VideoCapture(pipeline, cv2.CAP_GSTREAMER)
            if cap.isOpened():
                ok, img = cap.read()
                if ok and img is not None and img.size > 0:
                    return cap, f"{p} (gstreamer)"
            cap.release()
            cap = cv2.VideoCapture(p, cv2.CAP_V4L2)
            if cap.isOpened():
                ok, img = cap.read()
                if ok and img is not None and img.size > 0:
                    return cap, f"{p} (v4l2)"
            cap.release()
        return None, ""

    def _run(self):
        cap = None
        while not self._stop.is_set():
            if cap is None:
                cap, dev = self._pick_device()
                if cap is None:
                    with self.lock:
                        self.online = False
                    time.sleep(2.0)
                    continue
                with self.lock:
                    self.online = True
                    self.device = dev
                print(f"[camera] Opened Go2 front camera at {dev}", flush=True)
            ok, img = cap.read()
            if not ok or img is None:
                cap.release()
                cap = None
                with self.lock:
                    self.online = False
                time.sleep(1.0)
                continue
            ok_jpg, buf = cv2.imencode(".jpg", img, [int(cv2.IMWRITE_JPEG_QUALITY), 88])
            if ok_jpg:
                with self.lock:
                    self.frame_bgr = img
                    self.frame_jpeg = buf.tobytes()
                    self.frame_time = time.time()
                    self.height, self.width = img.shape[:2]
            time.sleep(0.05)

    def latest(self) -> tuple[np.ndarray | None, bytes | None, int, int]:
        with self.lock:
            return self.frame_bgr, self.frame_jpeg, self.width, self.height

    def stop(self):
        self._stop.set()


class TwinBridge:
    """Optional live pusher to Wendy Digital Twin (go/apps/digital-twin)."""

    def __init__(self, endpoint: str = ""):
        self.lock = threading.Lock()
        self.endpoint = endpoint.rstrip("/") if endpoint else ""
        self.room_id = ""
        self.model_revision = ""
        self.last_push = 0.0
        self.pushes = 0
        self.last_error = ""

    def configure(self, endpoint: str, room_id: str = "") -> dict:
        with self.lock:
            self.endpoint = endpoint.rstrip("/")
            self.room_id = room_id
            self.model_revision = ""
            self.last_error = ""
        return self.status()

    def _ensure_room(self) -> bool:
        if not self.endpoint:
            return False
        if self.room_id and self.model_revision:
            return True
        try:
            rid = self.room_id or str(uuid.uuid4())
            rev = str(uuid.uuid4())
            payload = json.dumps({
                "site": {
                    "version": 1,
                    "id": rid,
                    "modelRevision": rev,
                    "name": "Go2 Hesai XT-16 Room",
                    "metresPerModelUnit": 1.0,
                    "cameras": [],
                },
                "revision": 0,
                "removed": False,
            }).encode()
            req = urllib.request.Request(
                f"{self.endpoint}/v1/rooms/{rid}",
                data=payload,
                method="PUT",
                headers={"Content-Type": "application/json"},
            )
            with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(req, timeout=4.0) as resp:
                room = json.load(resp)
            self.room_id = room["site"]["id"]
            self.model_revision = room["site"]["modelRevision"]
            self.last_error = ""
            return True
        except Exception as exc:
            self.last_error = str(exc)
            return False

    def maybe_push(self, world_xyz: np.ndarray):
        with self.lock:
            if not self.endpoint:
                return
            now = time.monotonic()
            if now - self.last_push < 1.0:
                return
            self.last_push = now
            if not self._ensure_room():
                return
            endpoint, rid, rev = self.endpoint, self.room_id, self.model_revision

        step = max(1, world_xyz.shape[0] // 6000)
        pts = world_xyz[::step]
        body = json.dumps({
            "source": "go2:hesai-xt16",
            "sequence": time.time_ns(),
            "modelRevision": rev,
            "points": [{"x": float(p[0]), "y": float(p[2]), "z": float(-p[1])} for p in pts],
        }).encode()
        try:
            req = urllib.request.Request(
                f"{endpoint}/v1/rooms/{rid}/contributions",
                data=body,
                method="POST",
                headers={"Content-Type": "application/json"},
            )
            with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(req, timeout=3.0):
                pass
            with self.lock:
                self.pushes += 1
                self.last_error = ""
        except Exception as exc:
            with self.lock:
                self.last_error = str(exc)

    def status(self) -> dict:
        with self.lock:
            return {
                "endpoint": self.endpoint,
                "room_id": self.room_id,
                "pushes": self.pushes,
                "last_error": self.last_error,
            }


class SlamWorldState:
    def __init__(self, calib_source: str, elevs: np.ndarray, camera: CameraGrabber, twin: TwinBridge, collector: UdpSweepCollector):
        self.lock = threading.Lock()
        self.calib_source = calib_source
        self.elevs = [round(float(e), 2) for e in elevs]
        self.camera = camera
        self.twin = twin
        self.collector = collector
        self.explorer = FrontierExplorer(snap_keyframe_fn=self.snap_keyframe, iface=os.environ.get("GO2_IFACE", "enP8p1s0"))

        self.capture_dir = DATA_DIR / "capture"
        self.images_dir = self.capture_dir / "images"
        self.images_dir.mkdir(parents=True, exist_ok=True)

        self.scans_published = 0
        self.slam_rejected = 0
        self.last_slam_ms = 0.0
        self.last_scan_time = 0.0
        self.last_rpm = 0
        self.last_points_count = 0
        self.last_stats: dict = {}

        self.pose = np.eye(4, dtype=np.float64)
        self.last_map_insert_pose: np.ndarray | None = None
        self.last_map_insert_time = 0.0
        self.distance_traveled = 0.0
        self.trajectory: list[list[float]] = [[0.0, 0.0, 0.0]]
        self.voxels: dict[tuple[int, int, int], tuple[float, float, float, float, int, int, int]] = {}
        self.cached_map_preview: list[list] = []
        self.keyframes: list[dict] = []
        self.last_kf_pose: np.ndarray | None = None
        self.last_linear_speed = 0.0
        self.last_angular_speed = 0.0
        self.slam = self._make_slam()

        # Unitree chin L1 diagnostic state
        self.chin_cloud_count = 0
        self.chin_last_cloud_time = 0.0
        self.chin_server_logs: list[str] = []
        self.chin_selftest: str = ""
        self.chin_servicestate: str = ""
        self.chin_switch_fn = None

    def _make_slam(self) -> KissICP:
        cfg = KISSConfig()
        cfg.data.max_range = 30.0
        cfg.data.min_range = 0.45
        cfg.data.deskew = False
        cfg.mapping.voxel_size = 0.25
        cfg.mapping.max_points_per_voxel = 12
        return KissICP(cfg)

    def reset(self):
        self.explorer.stop("Map reset")
        self.explorer.reset_grid()
        with self.lock:
            self.slam = self._make_slam()
            self.pose = np.eye(4, dtype=np.float64)
            self.last_map_insert_pose = None
            self.last_map_insert_time = 0.0
            self.distance_traveled = 0.0
            self.slam_rejected = 0
            self.trajectory = [[0.0, 0.0, 0.0]]
            self.voxels.clear()
            self.cached_map_preview = []
            self.keyframes.clear()
            self.last_kf_pose = None
            shutil.rmtree(self.images_dir, ignore_errors=True)
            self.images_dir.mkdir(parents=True, exist_ok=True)
            tfile = self.capture_dir / "transforms.json"
            if tfile.exists():
                tfile.unlink()
        print("[slam] Reset map and capture buffer", flush=True)

    def _project_colors_and_insert(self, world_pts: np.ndarray, local_pts: np.ndarray, intensities: np.ndarray, bgr: np.ndarray | None):
        # Stride scan to at most 6,000 points for fast <5 ms voxel map insertion
        stride = max(1, world_pts.shape[0] // 6000)
        wpts = world_pts[::stride]
        lpts = local_pts[::stride]
        ints = intensities[::stride]

        rgb_arr = None
        if bgr is not None and bgr.size > 0:
            h, w = bgr.shape[:2]
            fx = fy = 0.55 * w
            cx, cy = w * 0.5, h * 0.5
            cz = lpts[:, 0] - 0.12
            cx_3d = -lpts[:, 1]
            cy_3d = -(lpts[:, 2] + 0.10)
            in_front = cz > 0.30
            u = np.where(in_front, (fx * cx_3d / np.where(in_front, cz, 1.0) + cx), -1.0).astype(np.int32)
            v = np.where(in_front, (fy * cy_3d / np.where(in_front, cz, 1.0) + cy), -1.0).astype(np.int32)
            inside = in_front & (u >= 0) & (u < w) & (v >= 0) & (v < h)
            rgb_arr = np.full((lpts.shape[0], 3), -1, dtype=np.int16)
            if np.any(inside):
                colors_bgr = bgr[v[inside], u[inside]]
                rgb_arr[inside, 0] = colors_bgr[:, 2]
                rgb_arr[inside, 1] = colors_bgr[:, 1]
                rgb_arr[inside, 2] = colors_bgr[:, 0]

        inv = 1.0 / VOXEL_SIZE_M
        keys = np.floor(wpts * inv).astype(np.int32)
        _, uniq_idx = np.unique(keys, axis=0, return_index=True)
        for idx in uniq_idx:
            if len(self.voxels) >= MAX_MAP_VOXELS:
                break
            k = (int(keys[idx, 0]), int(keys[idx, 1]), int(keys[idx, 2]))
            px, py, pz = float(wpts[idx, 0]), float(wpts[idx, 1]), float(wpts[idx, 2])
            inten = float(ints[idx])
            r_c, g_c, b_c = (-1, -1, -1) if rgb_arr is None else (int(rgb_arr[idx, 0]), int(rgb_arr[idx, 1]), int(rgb_arr[idx, 2]))
            existing = self.voxels.get(k)
            if existing is None or (existing[4] < 0 and r_c >= 0):
                self.voxels[k] = (px, py, pz, inten, r_c, g_c, b_c)

        vals = list(self.voxels.values())
        pstep = max(1, len(vals) // 16000)
        self.cached_map_preview = [[round(v[0], 3), round(v[1], 3), round(v[2], 3), v[4], v[5], v[6]] for v in vals[::pstep]]

    def _save_keyframe_locked(self, pose: np.ndarray, force: bool = False) -> bool:
        _, jpg, w, h = self.camera.latest()
        if jpg is None or w == 0 or h == 0:
            return False
        if not force and self.last_kf_pose is not None:
            dp = float(np.linalg.norm(pose[:3, 3] - self.last_kf_pose[:3, 3]))
            dyaw = abs(math.degrees(rot_to_yaw(pose[:3, :3]) - rot_to_yaw(self.last_kf_pose[:3, :3])))
            dyaw = min(dyaw, 360.0 - dyaw)
            if dp < KEYFRAME_DIST_M and dyaw < KEYFRAME_YAW_DEG:
                return False
        idx = len(self.keyframes)
        fname = f"images/frame_{idx:05d}.jpg"
        (self.capture_dir / fname).write_bytes(jpg)
        ros_to_gl = np.array([
            [0.0, -1.0, 0.0, 0.0],
            [0.0, 0.0, 1.0, 0.0],
            [-1.0, 0.0, 0.0, 0.0],
            [0.0, 0.0, 0.0, 1.0],
        ], dtype=np.float64)
        cam_in_lidar = np.eye(4, dtype=np.float64)
        cam_in_lidar[0, 3] = 0.12
        cam_in_lidar[2, 3] = -0.10
        c2w = pose @ cam_in_lidar @ ros_to_gl.T
        self.keyframes.append({
            "file_path": fname,
            "transform_matrix": c2w.tolist(),
            "ros_lidar_pose": pose.tolist(),
            "timestamp_unix": round(time.time(), 3),
        })
        self.last_kf_pose = pose.copy()
        fx = fy = 0.55 * w
        transforms = {
            "camera_model": "OPENCV",
            "fl_x": fx,
            "fl_y": fy,
            "cx": w * 0.5,
            "cy": h * 0.5,
            "w": w,
            "h": h,
            "k1": 0.0,
            "k2": 0.0,
            "p1": 0.0,
            "p2": 0.0,
            "ply_file_path": "points3d.ply",
            "frames": self.keyframes,
        }
        (self.capture_dir / "transforms.json").write_text(json.dumps(transforms, indent=2))
        return True

    def snap_keyframe(self) -> bool:
        with self.lock:
            return self._save_keyframe_locked(self.pose, force=True)

    def process_sweep(self, pts_xyzi: np.ndarray, rpm: int) -> tuple[np.ndarray, np.ndarray]:
        t0 = time.monotonic()
        # Subsample to ~8,000 points for fast, consistent ~10 ms KISS-ICP registration
        step_sub = max(1, pts_xyzi.shape[0] // 8000)
        xyz_icp = pts_xyzi[::step_sub, :3].astype(np.float64)
        ts_icp = np.zeros(xyz_icp.shape[0], dtype=np.float64)
        xyz_full = pts_xyzi[:, :3].astype(np.float64)
        intensities = pts_xyzi[:, 3]
        bgr, _, _, _ = self.camera.latest()

        with self.lock:
            prev_pose = self.pose.copy()
            prev_yaw = rot_to_yaw(prev_pose[:3, :3])
            prev_time = self.last_scan_time
            self.slam.register_frame(xyz_icp, ts_icp)
            cand_pose = self.slam.last_pose.copy()

            now = time.time()
            dt = max(0.05, now - prev_time) if prev_time > 0 else 0.1
            step_d = float(np.linalg.norm(cand_pose[:3, 3] - prev_pose[:3, 3]))
            cand_yaw = rot_to_yaw(cand_pose[:3, :3])
            dyaw = abs(math.atan2(math.sin(cand_yaw - prev_yaw), math.cos(cand_yaw - prev_yaw)))
            dyaw_deg = math.degrees(dyaw)

            # Physical motion gate: reject impossible single-frame jumps
            if self.scans_published > 2 and (step_d > MAX_SLAM_STEP_M or dyaw_deg > MAX_SLAM_STEP_DEG):
                self.slam_rejected += 1
                pose = prev_pose
                cur_yaw = prev_yaw
                self.slam.poses[-1] = prev_pose.copy()
                self.last_linear_speed = 0.0
                self.last_angular_speed = 0.0
            elif step_d < STATIONARY_DIST_M and dyaw_deg < STATIONARY_YAW_DEG:
                # Stationary deadband: keep pose locked, zero drift accumulation
                pose = prev_pose
                cur_yaw = prev_yaw
                self.last_linear_speed = 0.0
                self.last_angular_speed = 0.0
            else:
                pose = cand_pose
                cur_yaw = cand_yaw
                self.pose = pose
                self.last_linear_speed = step_d / dt
                self.last_angular_speed = dyaw / dt
                self.distance_traveled += step_d
                self.trajectory.append([round(float(pose[0, 3]), 3), round(float(pose[1, 3]), 3), round(float(pose[2, 3]), 3)])
                if len(self.trajectory) > 4000:
                    self.trajectory = self.trajectory[-4000:]

            world_pts = (xyz_full @ pose[:3, :3].T) + pose[:3, 3]

            # Update global voxel map on first scan, on motion >= 5 cm / 3 deg, or every 2 s
            need_map_insert = self.last_map_insert_pose is None or (now - self.last_map_insert_time >= 2.0)
            if not need_map_insert and self.last_map_insert_pose is not None:
                md = float(np.linalg.norm(pose[:3, 3] - self.last_map_insert_pose[:3, 3]))
                my = abs(math.degrees(cur_yaw - rot_to_yaw(self.last_map_insert_pose[:3, :3])))
                if md >= 0.05 or my >= 3.0:
                    need_map_insert = True
            if need_map_insert:
                self._project_colors_and_insert(world_pts, xyz_full, intensities, bgr)
                self.last_map_insert_pose = pose.copy()
                self.last_map_insert_time = now

            # Blur-free keyframe gating
            low_blur = self.last_linear_speed < 0.18 and self.last_angular_speed < 0.25
            if low_blur or len(self.keyframes) == 0:
                self._save_keyframe_locked(pose, force=(len(self.keyframes) == 0))

            self.scans_published += 1
            self.last_scan_time = now
            self.last_rpm = rpm
            self.last_points_count = int(pts_xyzi.shape[0])
            self.last_slam_ms = round((time.monotonic() - t0) * 1000.0, 1)
            r = np.linalg.norm(xyz_full, axis=1)
            self.last_stats = {
                "slam_engine": "kiss-icp",
                "slam_ms": self.last_slam_ms,
                "slam_rejected": self.slam_rejected,
                "sweeps_dropped": self.collector.sweeps_dropped,
                "topic": HESAI_TOPIC,
                "map_topic": "/hesai/map",
                "odom_topic": "/hesai/odom",
                "frame_id": HESAI_FRAME_ID,
                "map_frame": MAP_FRAME_ID,
                "lidar_ip": HESAI_IP,
                "udp_port": HESAI_UDP_PORT,
                "calibration_source": self.calib_source,
                "beam_elevations_deg": self.elevs,
                "packets_rx": self.collector.packets_rx,
                "scans_published": self.scans_published,
                "rpm": rpm,
                "points": self.last_points_count,
                "map_voxels": len(self.voxels),
                "distance_traveled_m": round(self.distance_traveled, 3),
                "keyframes_captured": len(self.keyframes),
                "camera_online": self.camera.online,
                "camera_device": self.camera.device,
                "camera_resolution": [self.camera.width, self.camera.height],
                "slam_pose": {
                    "x": round(float(pose[0, 3]), 4),
                    "y": round(float(pose[1, 3]), 4),
                    "z": round(float(pose[2, 3]), 4),
                    "yaw_deg": round(math.degrees(cur_yaw), 2),
                },
                "range_m": {
                    "min": round(float(np.min(r)), 3),
                    "median": round(float(np.median(r)), 3),
                    "p90": round(float(np.percentile(r, 90)), 3),
                    "max": round(float(np.max(r)), 3),
                },
                "explorer": self.explorer.status(),
                "chin_lidar": self.chin_lidar_status_locked(),
                "twin": self.twin.status(),
                "timestamp_unix": round(now, 3),
            }

        self.explorer.ingest_scan(xyz_full, world_pts, float(pose[0, 3]), float(pose[1, 3]), cur_yaw)
        self.twin.maybe_push(world_pts)
        return pose, world_pts

    def chin_lidar_status_locked(self) -> dict:
        age = round(time.time() - self.chin_last_cloud_time, 2) if self.chin_last_cloud_time else None
        return {
            "cloud_samples": self.chin_cloud_count,
            "last_cloud_age_s": age,
            "server_logs": self.chin_server_logs[-10:],
            "selftest": self.chin_selftest[:600],
            "servicestate": self.chin_servicestate[:600],
        }

    def chin_lidar_status(self) -> dict:
        with self.lock:
            return self.chin_lidar_status_locked()

    def export_map_xyzi(self) -> np.ndarray:
        with self.lock:
            if not self.voxels:
                return np.empty((0, 4), dtype=np.float32)
            vals = list(self.voxels.values())
        step = max(1, len(vals) // 25000)
        return np.array([(v[0], v[1], v[2], v[3]) for v in vals[::step]], dtype=np.float32)

    def export_ply_bytes(self) -> bytes:
        with self.lock:
            vals = list(self.voxels.values())
        buf = io.StringIO()
        buf.write("ply\nformat ascii 1.0\n")
        buf.write(f"element vertex {len(vals)}\n")
        buf.write("property float x\nproperty float y\nproperty float z\n")
        buf.write("property uchar red\nproperty uchar green\nproperty uchar blue\n")
        buf.write("end_header\n")
        for x, y, z, inten, r_c, g_c, b_c in vals:
            if r_c < 0:
                g = max(40, min(255, int(60 + inten * 1.5)))
                r_c, g_c, b_c = g, g, g
            buf.write(f"{x:.4f} {y:.4f} {z:.4f} {r_c} {g_c} {b_c}\n")
        return buf.getvalue().encode("ascii")

    def export_capture_tar_gz(self) -> bytes:
        ply_bytes = self.export_ply_bytes()
        (self.capture_dir / "points3d.ply").write_bytes(ply_bytes)
        out = io.BytesIO()
        with tarfile.open(fileobj=out, mode="w:gz") as tar:
            for item in sorted(self.capture_dir.rglob("*")):
                if item.is_file():
                    tar.add(item, arcname=str(item.relative_to(self.capture_dir)))
        return out.getvalue()

    def snapshot_status(self) -> dict:
        with self.lock:
            base = dict(self.last_stats) if self.last_stats else {
                "slam_engine": "kiss-icp",
                "topic": HESAI_TOPIC,
                "frame_id": HESAI_FRAME_ID,
                "packets_rx": self.collector.packets_rx,
                "scans_published": self.scans_published,
                "map_voxels": len(self.voxels),
                "camera_online": self.camera.online,
                "camera_device": self.camera.device,
                "twin": self.twin.status(),
            }
            base["age_s"] = round(time.time() - self.last_scan_time, 3) if self.last_scan_time else None
            return base

    def snapshot_map_json(self) -> dict:
        with self.lock:
            pts = list(self.cached_map_preview)
            p = self.pose
            pose = [round(float(p[0, 3]), 3), round(float(p[1, 3]), 3), round(float(p[2, 3]), 3), round(rot_to_yaw(p[:3, :3]), 3)]
            traj = self.trajectory[-1000:]
        exp = self.explorer.status()
        return {"points": pts, "traj": traj, "pose": pose, "frontiers": exp["frontiers"], "path": exp["path"], "goal": exp["goal"]}


def start_http_server(state: SlamWorldState, port: int) -> ThreadingHTTPServer:
    viewer_html = Path("/app/viewer.html").read_bytes()

    class Handler(BaseHTTPRequestHandler):
        def _send(self, code: int, content_type: str, body: bytes, extra_headers: dict | None = None):
            self.send_response(code)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            if extra_headers:
                for k, v in extra_headers.items():
                    self.send_header(k, v)
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            path = self.path.split("?", 1)[0]
            if path == "/":
                self._send(200, "text/html; charset=utf-8", viewer_html)
            elif path == "/health":
                self._send(200, "text/plain", b"ok\n")
            elif path == "/status":
                self._send(200, "application/json", json.dumps(state.snapshot_status(), indent=2).encode())
            elif path == "/map.json":
                self._send(200, "application/json", json.dumps(state.snapshot_map_json()).encode())
            elif path == "/map.ply":
                self._send(200, "application/octet-stream", state.export_ply_bytes(),
                           {"Content-Disposition": 'attachment; filename="go2_room_map.ply"'})
            elif path == "/capture.tar.gz":
                self._send(200, "application/gzip", state.export_capture_tar_gz(),
                           {"Content-Disposition": 'attachment; filename="go2_3dgs_capture.tar.gz"'})
            elif path == "/camera.jpg":
                _, jpg, _, _ = state.camera.latest()
                if jpg is None:
                    self._send(404, "text/plain", b"no camera frame yet\n")
                else:
                    self._send(200, "image/jpeg", jpg)
            elif path == "/explore/status":
                self._send(200, "application/json", json.dumps(state.explorer.status(), indent=2).encode())
            elif path == "/chin-lidar/status":
                self._send(200, "application/json", json.dumps(state.chin_lidar_status(), indent=2).encode())
            else:
                self._send(404, "text/plain", b"not found\n")

        def do_POST(self):
            path = self.path.split("?", 1)[0]
            n = int(self.headers.get("Content-Length", "0") or "0")
            body = self.rfile.read(min(n, 65536)) if n > 0 else b""
            if path == "/reset":
                state.reset()
                self._send(200, "application/json", b'{"reset":true}\n')
            elif path == "/capture/keyframe":
                ok = state.snap_keyframe()
                self._send(200, "application/json", json.dumps({"captured": ok, "keyframes": len(state.keyframes)}).encode())
            elif path == "/explore/preview":
                self._send(200, "application/json", json.dumps(state.explorer.plan_preview(), indent=2).encode())
            elif path == "/explore/start":
                req = json.loads(body.decode() or "{}")
                st = state.explorer.start(
                    dry_run=bool(req.get("dry_run", False)),
                    max_waypoints=int(req.get("max_waypoints", 12)),
                    max_duration_s=float(req.get("max_duration_s", 180.0)),
                    pan_360=bool(req.get("pan_360", True)),
                )
                self._send(200, "application/json", json.dumps(st, indent=2).encode())
            elif path == "/explore/stop":
                st = state.explorer.stop("Stopped via HTTP API")
                self._send(200, "application/json", json.dumps(st, indent=2).encode())
            elif path == "/chin-lidar/enable":
                req = json.loads(body.decode() or "{}")
                val = str(req.get("value", "ON"))
                if state.chin_switch_fn:
                    state.chin_switch_fn(val)
                self._send(200, "application/json", json.dumps({"sent": val, "status": state.chin_lidar_status()}, indent=2).encode())
            elif path == "/twin/connect":
                try:
                    req = json.loads(body.decode() or "{}")
                    st = state.twin.configure(req.get("endpoint", ""), req.get("room_id", ""))
                    self._send(200, "application/json", json.dumps(st).encode())
                except Exception as exc:
                    self._send(400, "application/json", json.dumps({"error": str(exc)}).encode())
            else:
                self._send(404, "text/plain", b"not found\n")

        def log_message(self, format, *args):
            return

    server = ThreadingHTTPServer(("0.0.0.0", port), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    print(f"[hesai] Live 3D SLAM viewer & API listening on http://0.0.0.0:{port}", flush=True)
    return server


class HesaiSlamNode(Node):
    def __init__(self, state: SlamWorldState):
        super().__init__("hesai_xt16_slam")
        self.state = state

        qos = QoSProfile(
            history=HistoryPolicy.KEEP_LAST,
            depth=5,
            reliability=ReliabilityPolicy.RELIABLE,
            durability=DurabilityPolicy.VOLATILE,
        )
        self.pub_cloud = self.create_publisher(PointCloud2, HESAI_TOPIC, qos)
        self.pub_map = self.create_publisher(PointCloud2, "/hesai/map", qos)
        self.pub_odom = self.create_publisher(Odometry, "/hesai/odom", qos)
        self.pub_status = self.create_publisher(String, "/hesai/status", qos)
        self.pub_chin_switch = self.create_publisher(String, "/utlidar/switch", qos)
        self.tf_broadcaster = TransformBroadcaster(self)
        self.last_map_pub = 0.0
        self.last_status_pub = 0.0

        sub_be = QoSProfile(
            history=HistoryPolicy.KEEP_LAST,
            depth=5,
            reliability=ReliabilityPolicy.BEST_EFFORT,
            durability=DurabilityPolicy.VOLATILE,
        )
        self.create_subscription(PointCloud2, "/utlidar/cloud", self._on_chin_cloud, sub_be)
        self.create_subscription(String, "/utlidar/server_log", self._on_chin_log, sub_be)
        self.create_subscription(String, "/selftest", self._on_selftest, sub_be)
        self.create_subscription(String, "/servicestate", self._on_servicestate, sub_be)
        self.state.chin_switch_fn = self.send_chin_switch

    def send_chin_switch(self, val: str):
        msg = String()
        msg.data = val
        self.pub_chin_switch.publish(msg)

    def _on_chin_cloud(self, _msg: PointCloud2):
        with self.state.lock:
            self.state.chin_cloud_count += 1
            self.state.chin_last_cloud_time = time.time()

    def _on_chin_log(self, msg: String):
        with self.state.lock:
            self.state.chin_server_logs.append(msg.data[:300])
            if len(self.state.chin_server_logs) > 30:
                self.state.chin_server_logs = self.state.chin_server_logs[-30:]

    def _on_selftest(self, msg: String):
        with self.state.lock:
            self.state.chin_selftest = msg.data

    def _on_servicestate(self, msg: String):
        with self.state.lock:
            self.state.chin_servicestate = msg.data

    def _make_cloud(self, pts: np.ndarray, stamp, frame_id: str) -> PointCloud2:
        msg = PointCloud2()
        msg.header.stamp = stamp
        msg.header.frame_id = frame_id
        msg.height = 1
        msg.width = int(pts.shape[0])
        msg.fields = POINT_FIELDS_XYZI
        msg.is_bigendian = False
        msg.point_step = 16
        msg.row_step = 16 * msg.width
        msg.is_dense = True
        msg.data = pts.astype(np.float32, copy=False).tobytes()
        return msg

    def publish_sweep(self, pts: np.ndarray, rpm: int):
        if pts.shape[0] < 64:
            return
        stamp = self.get_clock().now().to_msg()
        pose, _ = self.state.process_sweep(pts, rpm)

        qx, qy, qz, qw = rot_to_quat(pose[:3, :3])
        tf = TransformStamped()
        tf.header.stamp = stamp
        tf.header.frame_id = MAP_FRAME_ID
        tf.child_frame_id = HESAI_FRAME_ID
        tf.transform.translation.x = float(pose[0, 3])
        tf.transform.translation.y = float(pose[1, 3])
        tf.transform.translation.z = float(pose[2, 3])
        tf.transform.rotation.x = qx
        tf.transform.rotation.y = qy
        tf.transform.rotation.z = qz
        tf.transform.rotation.w = qw
        self.tf_broadcaster.sendTransform(tf)

        odom = Odometry()
        odom.header.stamp = stamp
        odom.header.frame_id = MAP_FRAME_ID
        odom.child_frame_id = HESAI_FRAME_ID
        odom.pose.pose.position.x = float(pose[0, 3])
        odom.pose.pose.position.y = float(pose[1, 3])
        odom.pose.pose.position.z = float(pose[2, 3])
        odom.pose.pose.orientation.x = qx
        odom.pose.pose.orientation.y = qy
        odom.pose.pose.orientation.z = qz
        odom.pose.pose.orientation.w = qw
        self.pub_odom.publish(odom)

        self.pub_cloud.publish(self._make_cloud(pts, stamp, HESAI_FRAME_ID))

        t = time.monotonic()
        if t - self.last_map_pub >= 2.0:
            self.last_map_pub = t
            map_pts = self.state.export_map_xyzi()
            if map_pts.shape[0] > 0:
                self.pub_map.publish(self._make_cloud(map_pts, stamp, MAP_FRAME_ID))
        if t - self.last_status_pub >= 0.5:
            self.last_status_pub = t
            s = String()
            s.data = json.dumps(self.state.snapshot_status())
            self.pub_status.publish(s)


def main():
    elevs, azims, calib_source = fetch_xt16_calibration(HESAI_IP, HESAI_PTC_PORT)
    print(f"[hesai] Calibration loaded ({calib_source}): {[round(float(e), 2) for e in elevs]}", flush=True)
    collector = UdpSweepCollector(HESAI_UDP_PORT, elevs, azims)
    camera = CameraGrabber()
    twin = TwinBridge(TWIN_ENDPOINT_INIT)
    state = SlamWorldState(calib_source, elevs, camera, twin, collector)
    http_server = start_http_server(state, HTTP_PORT)

    rclpy.init()
    node = HesaiSlamNode(state)
    print(f"[hesai] Dedicated UDP collector + real-time KISS-ICP SLAM active on :{HESAI_UDP_PORT}", flush=True)

    try:
        while rclpy.ok():
            item = collector.pop(timeout=0.1)
            if item is not None:
                pts, rpm, _ = item
                node.publish_sweep(pts, rpm)
            rclpy.spin_once(node, timeout_sec=0.0)
    except KeyboardInterrupt:
        pass
    finally:
        collector.stop()
        camera.stop()
        http_server.shutdown()
        node.destroy_node()
        rclpy.shutdown()


if __name__ == "__main__":
    main()
