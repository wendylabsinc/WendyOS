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
import queue
import shutil
import socket
import struct
import subprocess
import sys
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
HESAI_YAW_OFFSET_DEG = float(os.environ.get("HESAI_YAW_OFFSET_DEG", "180.0"))
HESAI_FRAME_ID = os.environ.get("HESAI_FRAME_ID", "hesai_lidar")
MAP_FRAME_ID = os.environ.get("HESAI_MAP_FRAME", "map")
HESAI_TOPIC = os.environ.get("HESAI_TOPIC", "/hesai/points")
HTTP_PORT = int(os.environ.get("HTTP_PORT", "8899"))
DATA_DIR = Path(os.environ.get("DATA_DIR", "/data"))
TWIN_ENDPOINT_INIT = os.environ.get("TWIN_ENDPOINT", "").strip()

VOXEL_SIZE_M = 0.06
MAX_MAP_VOXELS = 250_000
MAX_MAP_RANGE_M = 12.0       # Exclude stray >12 m glass/window reflections from indoor 3D room map
COARSE_RES_M = 0.08          # Undilated 8 cm wall grid so relocalization never slides along walls
COARSE_HALF_M = 20.0
COARSE_N = int((2.0 * COARSE_HALF_M) / COARSE_RES_M)  # 500 x 500 (~40m x 40m)
KEYFRAME_DIST_M = 0.30
KEYFRAME_YAW_DEG = 15.0
MAX_SLAM_STEP_M = 0.25       # Reject physically impossible >2.5 m/s single-scan teleport
MAX_SLAM_STEP_DEG = 18.0     # Reject physically impossible >180 deg/s single-scan spin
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


def wrap_angle(a: float) -> float:
    return math.atan2(math.sin(a), math.cos(a))


def make_planar_pose(x: float, y: float, yaw: float) -> np.ndarray:
    c, s = math.cos(yaw), math.sin(yaw)
    T = np.eye(4, dtype=np.float64)
    T[0, 0], T[0, 1] = c, -s
    T[1, 0], T[1, 1] = s, c
    T[0, 3], T[1, 3], T[2, 3] = x, y, 0.0
    return T


def level_points_by_imu(xyz: np.ndarray, roll: float, pitch: float) -> np.ndarray:
    """Gravity-level body-frame points using Go2 IMU roll & pitch (clamped to +/- 20 deg)."""
    r = max(-0.35, min(0.35, float(roll)))
    p = max(-0.35, min(0.35, float(pitch)))
    if abs(r) < 0.005 and abs(p) < 0.005:
        return xyz
    cr, sr = math.cos(r), math.sin(r)
    cp, sp = math.cos(p), math.sin(p)
    # Body-to-level rotation: R_y(pitch) @ R_x(roll)
    R = np.array([
        [cp, sp * sr, sp * cr],
        [0.0, cr, -sr],
        [-sp, cp * sr, cp * cr],
    ], dtype=xyz.dtype)
    return xyz @ R.T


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
    """Dedicated non-blocking UDP thread that captures raw packets at wire speed
    and batch-decodes each complete 360-degree sweep in one vectorized NumPy pass."""

    def __init__(self, port: int, elevs: np.ndarray, azims: np.ndarray):
        self.port = port
        self.cos_el = np.cos(np.deg2rad(elevs)).astype(np.float32)
        self.sin_el = np.sin(np.deg2rad(elevs)).astype(np.float32)
        self.az_off_deg = azims.astype(np.float32)
        self.yaw_offset_deg = float(HESAI_YAW_OFFSET_DEG)
        yaw_rad = math.radians(self.yaw_offset_deg)
        self.cos_yaw = np.float32(math.cos(yaw_rad))
        self.sin_yaw = np.float32(math.sin(yaw_rad))

        self.packets_rx = 0
        self.sweeps_dropped = 0
        self._lock = threading.Lock()
        self._ready = threading.Event()
        self._latest: tuple[list[bytes], int, float] | None = None
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def set_yaw_offset_deg(self, deg: float) -> float:
        deg = ((float(deg) + 180.0) % 360.0) - 180.0
        yaw_rad = math.radians(deg)
        self.yaw_offset_deg = deg
        self.cos_yaw = np.float32(math.cos(yaw_rad))
        self.sin_yaw = np.float32(math.sin(yaw_rad))
        print(f"[hesai] Updated HESAI_YAW_OFFSET_DEG -> {deg:.1f} deg", flush=True)
        return deg

    def decode_sweep_packets(self, raw_pkts: list[bytes]) -> np.ndarray | None:
        if not raw_pkts:
            return None
        first = raw_pkts[0]
        if len(first) < 32 or first[0] != 0xEE or first[1] != 0xFF:
            return None
        laser_num, block_num, _, dis_unit_mm, _, _ = struct.unpack_from("<BBBBBB", first, 6)
        if laser_num != 16 or block_num == 0:
            return None
        block_size = 2 + laser_num * 4
        body_end = 12 + block_num * block_size
        pkt_len = len(first)
        if pkt_len < body_end + 13:
            return None

        same_len = [p for p in raw_pkts if len(p) == pkt_len]
        if not same_len:
            return None
        buf = np.frombuffer(b"".join(same_len), dtype=np.uint8).reshape(len(same_len), pkt_len)
        blocks = buf[:, 12:body_end].reshape(len(same_len), block_num, block_size)

        # Dual-return XT-16 repeats each azimuth in pairs of blocks (return 1 & return 2);
        # keep even blocks for crisp, non-duplicated geometry.
        if block_num == 8:
            az0 = int(blocks[0, 0, 0]) | (int(blocks[0, 0, 1]) << 8)
            az1 = int(blocks[0, 1, 0]) | (int(blocks[0, 1, 1]) << 8)
            if abs(az0 - az1) < 5:
                blocks = blocks[:, 0::2, :]
        flat = blocks.reshape(-1, block_size)
        az_u16 = flat[:, 0].astype(np.uint16) | (flat[:, 1].astype(np.uint16) << 8)
        az_deg = az_u16.astype(np.float32) * 0.01

        ch = flat[:, 2:].reshape(-1, laser_num, 4)
        dist_u16 = ch[:, :, 0].astype(np.uint16) | (ch[:, :, 1].astype(np.uint16) << 8)
        refl = ch[:, :, 2].astype(np.float32)
        r = dist_u16.astype(np.float32) * (dis_unit_mm / 1000.0)

        valid = (r >= 0.42) & (r <= 40.0)
        n_valid = int(np.count_nonzero(valid))
        if n_valid < 64:
            return None

        az_rad = np.deg2rad(az_deg[:, None] + self.az_off_deg[None, :])
        cos_el = self.cos_el[None, :]
        sin_el = self.sin_el[None, :]
        hx = r * cos_el * np.sin(az_rad)
        hy = r * cos_el * np.cos(az_rad)
        hz = r * sin_el
        # REP-103 (x forward, y left, z up) + Hesai-to-Go2 mount yaw calibration
        x0 = hy[valid]
        y0 = -hx[valid]
        out = np.empty((n_valid, 4), dtype=np.float32)
        out[:, 0] = self.cos_yaw * x0 - self.sin_yaw * y0
        out[:, 1] = self.sin_yaw * x0 + self.cos_yaw * y0
        out[:, 2] = hz[valid]
        out[:, 3] = refl[valid]
        return out

    def _run(self):
        sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 16 * 1024 * 1024)
        sock.bind(("0.0.0.0", self.port))
        sock.settimeout(0.2)

        raw_pkts: list[bytes] = []
        prev_az = -1.0
        last_rpm = 0

        try:
            while not self._stop.is_set():
                try:
                    pkt, _ = sock.recvfrom(4096)
                except socket.timeout:
                    continue
                if len(pkt) < 80 or pkt[0] != 0xEE or pkt[1] != 0xFF:
                    continue
                self.packets_rx += 1
                block_num = pkt[7]
                block_size = 66
                body_end = 12 + block_num * block_size
                if len(pkt) < body_end + 13:
                    continue
                az_first = (pkt[12] | (pkt[13] << 8)) * 0.01
                last_off = 12 + (block_num - 1) * block_size
                az_last = (pkt[last_off] | (pkt[last_off + 1] << 8)) * 0.01
                rpm = pkt[body_end + 11] | (pkt[body_end + 12] << 8)
                if rpm > 0:
                    last_rpm = rpm

                wrapped = (prev_az > 300.0 and az_last < 60.0) or (az_first > 300.0 and az_last < 60.0)
                if wrapped:
                    if len(raw_pkts) >= 80:
                        batch = list(raw_pkts)
                        with self._lock:
                            if self._latest is not None:
                                self.sweeps_dropped += 1
                            self._latest = (batch, last_rpm, time.monotonic())
                        self._ready.set()
                    raw_pkts.clear()
                raw_pkts.append(pkt)
                prev_az = az_last
                if len(raw_pkts) > 1500:
                    raw_pkts.clear()
        finally:
            sock.close()

    def pop(self, timeout: float = 0.25) -> tuple[np.ndarray, int, float] | None:
        if not self._ready.wait(timeout):
            return None
        with self._lock:
            item = self._latest
            self._latest = None
            self._ready.clear()
        if item is None:
            return None
        batch, rpm, ts = item
        pts = self.decode_sweep_packets(batch)
        if pts is None:
            return None
        return pts, rpm, ts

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
            if img.shape[1] > 640:
                scale = 640.0 / float(img.shape[1])
                img = cv2.resize(img, (640, max(1, int(round(img.shape[0] * scale)))), interpolation=cv2.INTER_AREA)
            ok_jpg, buf = cv2.imencode(".jpg", img, [int(cv2.IMWRITE_JPEG_QUALITY), 82])
            if ok_jpg:
                with self.lock:
                    self.frame_bgr = img
                    self.frame_jpeg = buf.tobytes()
                    self.frame_time = time.time()
                    self.height, self.width = img.shape[:2]
            # Throttle to ~3 Hz so software H.264/JPEG work never starves 10 Hz KISS-ICP
            time.sleep(0.30)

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


class ImuOdomClient:
    """Reads live Go2 IMU + leg odometry from isolated imu_worker.py subprocess."""

    def __init__(self, iface: str = "enP8p1s0"):
        self.iface = iface
        self.lock = threading.Lock()
        self._latest: dict | None = None
        self._last_rx_mono = 0.0
        self._error = ""
        self._proc: subprocess.Popen | None = None
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def _run(self):
        while not self._stop.is_set():
            try:
                env = os.environ.copy()
                env.pop("CYCLONEDDS_URI", None)
                proc = subprocess.Popen(
                    [sys.executable, "/app/imu_worker.py", self.iface],
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    text=True,
                    bufsize=1,
                    env=env,
                )
                self._proc = proc
                assert proc.stdout is not None
                for raw in proc.stdout:
                    if self._stop.is_set():
                        break
                    raw = raw.strip()
                    if not raw:
                        continue
                    try:
                        msg = json.loads(raw)
                    except Exception:
                        continue
                    if "ready" in msg:
                        print(f"[imu] Connected Go2 IMU/odometry stream on {self.iface}", flush=True)
                        continue
                    if msg.get("ok") is False:
                        with self.lock:
                            self._error = str(msg.get("error", "imu_worker error"))
                        break
                    with self.lock:
                        self._latest = msg
                        self._last_rx_mono = time.monotonic()
                        self._error = ""
                err = (proc.stderr.read() if proc.stderr else "").strip()
                if err:
                    with self.lock:
                        self._error = err[-300:]
            except Exception as exc:
                with self.lock:
                    self._error = str(exc)
            time.sleep(2.0)

    def latest(self) -> dict | None:
        with self.lock:
            if self._latest is None:
                return None
            out = dict(self._latest)
            age = time.monotonic() - self._last_rx_mono
            out["age_s"] = round(age, 3)
            out["online"] = age < 0.6
            return out

    def status(self) -> dict:
        cur = self.latest()
        if cur is None:
            with self.lock:
                return {"online": False, "error": self._error}
        return {
            "online": cur["online"],
            "age_s": cur["age_s"],
            "roll_deg": round(math.degrees(cur["roll"]), 2),
            "pitch_deg": round(math.degrees(cur["pitch"]), 2),
            "yaw_deg": round(math.degrees(cur["yaw"]), 2),
            "gz_deg_s": round(math.degrees(cur["gz"]), 2),
            "odom_xy": [round(cur["px"], 3), round(cur["py"], 3)],
            "vel_xy": [round(cur["vx"], 2), round(cur["vy"], 2)],
            "mode": cur.get("mode", -1),
        }

    def stop(self):
        self._stop.set()
        if self._proc is not None:
            try:
                self._proc.terminate()
            except Exception:
                pass


class SlamWorldState:
    def __init__(self, calib_source: str, elevs: np.ndarray, camera: CameraGrabber, twin: TwinBridge, collector: UdpSweepCollector, imu: ImuOdomClient):
        self.lock = threading.Lock()
        self.map_lock = threading.Lock()
        self.calib_source = calib_source
        self.elevs = [round(float(e), 2) for e in elevs]
        self.camera = camera
        self.twin = twin
        self.collector = collector
        self.imu = imu
        self.explorer = FrontierExplorer(
            snap_keyframe_fn=self.snap_keyframe,
            relocalize_fn=self.relocalize_against_map,
            set_yaw_offset_fn=self.collector.set_yaw_offset_deg,
            iface=os.environ.get("GO2_IFACE", "enP8p1s0"),
        )

        self.capture_dir = DATA_DIR / "capture"
        self.images_dir = self.capture_dir / "images"
        self.images_dir.mkdir(parents=True, exist_ok=True)

        self.scans_published = 0
        self.slam_rejected = 0
        self.consecutive_rejects = 0
        self.slam_confidence = 1.0
        self.last_gyro_err_deg = 0.0
        self.last_odom_err_m = 0.0
        self.last_map_overlap = 1.0
        self.mismatch_reason = ""
        self.last_slam_ms = 0.0
        self.last_scan_time = 0.0
        self.last_rpm = 0
        self.last_points_count = 0
        self.last_stats: dict = {}

        self.pose = np.eye(4, dtype=np.float64)
        self.prev_imu_yaw: float | None = None
        self.imu_yaw_origin: float | None = None
        self.prev_imu_xy: tuple[float, float] | None = None
        self.last_leveled_obs: np.ndarray | None = None
        self.last_map_insert_pose: np.ndarray | None = None
        self.last_map_insert_time = 0.0
        self.distance_traveled = 0.0
        self.trajectory: list[list[float]] = [[0.0, 0.0, 0.0]]
        self.voxels: dict[tuple[int, int, int], tuple[float, float, float, float, int, int, int]] = {}
        self.coarse_grid = np.zeros((COARSE_N, COARSE_N), dtype=np.uint8)
        self.coarse_hits = 0
        self.cached_map_preview: list[list] = []
        self.cached_map_xyzi: np.ndarray = np.empty((0, 4), dtype=np.float32)
        self._last_preview_build = 0.0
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

        # Dedicated background map builder so 10 Hz SLAM thread never stalls on 250k voxel copies
        self._map_queue: queue.Queue = queue.Queue(maxsize=2)
        self._map_stop = threading.Event()
        self._map_thread = threading.Thread(target=self._map_worker_loop, daemon=True)
        self._map_thread.start()

    def stop(self):
        self._map_stop.set()

    def _map_worker_loop(self):
        while not self._map_stop.is_set():
            try:
                item = self._map_queue.get(timeout=0.25)
            except queue.Empty:
                continue
            world_pts, local_pts, intensities, bgr = item
            try:
                self._project_colors_and_insert(world_pts, local_pts, intensities, bgr)
            except Exception as exc:
                print(f"[map] Background insert error: {exc}", flush=True)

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
        while not self._map_queue.empty():
            try:
                self._map_queue.get_nowait()
            except queue.Empty:
                break
        with self.lock:
            self.slam = self._make_slam()
            self.pose = np.eye(4, dtype=np.float64)
            self.prev_imu_yaw = None
            self.imu_yaw_origin = None
            self.prev_imu_xy = None
            self.last_map_insert_pose = None
            self.last_map_insert_time = 0.0
            self.distance_traveled = 0.0
            self.slam_rejected = 0
            self.consecutive_rejects = 0
            self.slam_confidence = 1.0
            self.last_gyro_err_deg = 0.0
            self.last_odom_err_m = 0.0
            self.last_map_overlap = 1.0
            self.mismatch_reason = ""
            self.trajectory = [[0.0, 0.0, 0.0]]
            self.keyframes.clear()
            self.last_kf_pose = None
            shutil.rmtree(self.images_dir, ignore_errors=True)
            self.images_dir.mkdir(parents=True, exist_ok=True)
            tfile = self.capture_dir / "transforms.json"
            if tfile.exists():
                tfile.unlink()
        with self.map_lock:
            self.voxels.clear()
            self.coarse_grid.fill(0)
            self.coarse_hits = 0
            self.cached_map_preview = []
            self.cached_map_xyzi = np.empty((0, 4), dtype=np.float32)
        print("[slam] Reset map and capture buffer", flush=True)

    def _project_colors_and_insert(self, world_pts: np.ndarray, local_pts: np.ndarray, intensities: np.ndarray, bgr: np.ndarray | None):
        # Runs strictly in background MapBuilder thread so 10 Hz SLAM never stalls
        # Filter indoor range (<= 12 m) so glass/window reflections outside the room never pollute the map
        r_local = np.linalg.norm(local_pts, axis=1)
        in_range = (r_local >= 0.45) & (r_local <= MAX_MAP_RANGE_M)
        if not np.any(in_range):
            return
        w_in = world_pts[in_range]
        l_in = local_pts[in_range]
        i_in = intensities[in_range]

        stride = max(1, w_in.shape[0] // 6000)
        wpts = w_in[::stride]
        lpts = l_in[::stride]
        ints = i_in[::stride]

        # Guard against H.264 macroblock-corrupted frames (high grey/green blockiness)
        rgb_arr = None
        cam_ok = False
        if bgr is not None and bgr.size > 0:
            small = bgr[::8, ::8].astype(np.float32)
            # Corrupted H.264 P-frames show huge high-frequency blocky chroma/luma discontinuities
            dx_std = float(np.std(np.diff(small, axis=1)))
            cam_ok = 2.0 < dx_std < 38.0
        if cam_ok and bgr is not None:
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

        # Build SHARP undilated 8 cm 2D wall bitmap (z in [0.05, 1.6] m = walls/furniture only, no floor!)
        obs_mask = (wpts[:, 2] >= 0.05) & (wpts[:, 2] <= 1.60)
        if np.any(obs_mask):
            cix = np.floor((wpts[obs_mask, 0] + COARSE_HALF_M) / COARSE_RES_M).astype(np.int32)
            ciy = np.floor((wpts[obs_mask, 1] + COARSE_HALF_M) / COARSE_RES_M).astype(np.int32)
            inb = (cix >= 0) & (cix < COARSE_N) & (ciy >= 0) & (ciy < COARSE_N)
            cix, ciy = cix[inb], ciy[inb]
        else:
            cix = ciy = np.empty(0, dtype=np.int32)

        now_m = time.monotonic()
        with self.map_lock:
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
            if cix.size > 0:
                self.coarse_grid[cix, ciy] = 1
                self.coarse_hits = int(np.count_nonzero(self.coarse_grid))

            # Rebuild preview / ROS map cache at most once every 1.5 s (never per scan!)
            if now_m - self._last_preview_build >= 1.5 or not self.cached_map_preview:
                self._last_preview_build = now_m
                vals = list(self.voxels.values())
                pstep = max(1, len(vals) // 24000)
                self.cached_map_preview = [[round(v[0], 3), round(v[1], 3), round(v[2], 3), v[4], v[5], v[6]] for v in vals[::pstep]]
                rstep = max(1, len(vals) // 20000)
                self.cached_map_xyzi = np.array([(v[0], v[1], v[2], v[3]) for v in vals[::rstep]], dtype=np.float32)

    def _compute_map_overlap(self, local_obs_xy: np.ndarray, x: float, y: float, yaw: float, grid: np.ndarray, hits_count: int) -> float:
        if hits_count < 250 or local_obs_xy.shape[0] < 30:
            return 1.0
        c, s = math.cos(yaw), math.sin(yaw)
        wx = c * local_obs_xy[:, 0] - s * local_obs_xy[:, 1] + x
        wy = s * local_obs_xy[:, 0] + c * local_obs_xy[:, 1] + y
        ix = np.floor((wx + COARSE_HALF_M) / COARSE_RES_M).astype(np.int32)
        iy = np.floor((wy + COARSE_HALF_M) / COARSE_RES_M).astype(np.int32)
        inb = (ix >= 1) & (ix < COARSE_N - 1) & (iy >= 1) & (iy < COARSE_N - 1)
        if not np.any(inb):
            return 0.0
        ix_v, iy_v = ix[inb], iy[inb]
        # Exact 8 cm hit (weight 1.0) or 1-cell neighbor (weight 0.35) -> sharp peak, never slides along walls!
        exact = grid[ix_v, iy_v] > 0
        nbr = (grid[ix_v + 1, iy_v] | grid[ix_v - 1, iy_v] | grid[ix_v, iy_v + 1] | grid[ix_v, iy_v - 1]) > 0
        score = float(np.count_nonzero(exact)) + 0.35 * float(np.count_nonzero(nbr & (~exact)))
        return score / float(local_obs_xy.shape[0])

    def relocalize_against_map(self, search_xy_m: float = 0.32, search_yaw_deg: float = 16.0) -> dict:
        """Auto-calibrate pose against the undilated 8 cm wall map when walls diverge from before.
        NEVER slides along straight walls when already aligned (base_ov >= 0.42);
        requires >= +0.15 overlap gain and >= 0.50 final overlap to snap."""
        with self.lock:
            obs = self.last_leveled_obs
            cur_pose = self.pose.copy()
            imu_origin = self.imu_yaw_origin
        imu = self.imu.latest()
        imu_online = imu is not None and bool(imu.get("online"))
        with self.map_lock:
            grid = self.coarse_grid.copy()
            hits_count = self.coarse_hits
        if obs is None or obs.shape[0] < 40 or hits_count < 250:
            return {"confirmed": True, "overlap": 1.0, "reason": "map_too_small_yet", "dx": 0.0, "dy": 0.0, "dyaw_deg": 0.0}

        x0, y0 = float(cur_pose[0, 3]), float(cur_pose[1, 3])
        yaw0 = rot_to_yaw(cur_pose[:3, :3])
        # Seed angle search around Go2's absolute gyro heading if available (eliminates cumulative yaw drift!)
        seed_yaw = wrap_angle(float(imu["yaw"]) - imu_origin) if (imu_online and imu_origin is not None) else yaw0
        base_ov = self._compute_map_overlap(obs, x0, y0, yaw0, grid, hits_count)

        if base_ov >= 0.42 and abs(math.degrees(wrap_angle(seed_yaw - yaw0))) < 6.0:
            with self.lock:
                self.slam_confidence = max(self.slam_confidence, min(1.0, base_ov + 0.35))
                self.consecutive_rejects = 0
                self.mismatch_reason = ""
            return {"confirmed": True, "base_overlap": round(base_ov, 3), "overlap": round(base_ov, 3), "dx": 0.0, "dy": 0.0, "dyaw_deg": 0.0}

        best_score = base_ov
        best_ov = base_ov
        best = (x0, y0, yaw0)
        # Stage 1: coarse search (+/- 32 cm, +/- 16 deg around gyro-anchored yaw) with distance regularizer
        for ddeg in range(-int(search_yaw_deg), int(search_yaw_deg) + 1, 2):
            tyaw = wrap_angle(seed_yaw + math.radians(ddeg))
            for dx in (-0.32, -0.24, -0.16, -0.08, 0.0, 0.08, 0.16, 0.24, 0.32):
                for dy in (-0.32, -0.24, -0.16, -0.08, 0.0, 0.08, 0.16, 0.24, 0.32):
                    ov = self._compute_map_overlap(obs, x0 + dx, y0 + dy, tyaw, grid, hits_count)
                    reg = 0.06 * math.hypot(dx, dy) + 0.003 * abs(ddeg)
                    if ov - reg > best_score:
                        best_score = ov - reg
                        best_ov = ov
                        best = (x0 + dx, y0 + dy, tyaw)

        confirmed = best_ov >= 0.52
        nx, ny, nyaw = best
        corr_dx, corr_dy = nx - x0, ny - y0
        corr_dyaw_deg = math.degrees(wrap_angle(nyaw - yaw0))
        if confirmed and (best_ov >= base_ov + 0.15 or abs(corr_dyaw_deg) >= 6.0):
            snapped = make_planar_pose(nx, ny, nyaw)
            with self.lock:
                self.pose = snapped
                if hasattr(self.slam, "last_pose"):
                    self.slam.last_pose = snapped.copy()
                if hasattr(self.slam, "last_delta"):
                    self.slam.last_delta = np.eye(4, dtype=np.float64)
                self.slam_confidence = max(self.slam_confidence, min(1.0, best_ov + 0.30))
                self.consecutive_rejects = 0
                self.mismatch_reason = ""
            print(f"[slam] Auto-calibrated against walls: overlap {base_ov:.2f} -> {best_ov:.2f} (dx={corr_dx:.2f}m dy={corr_dy:.2f}m dyaw={corr_dyaw_deg:.1f}deg)", flush=True)
        elif confirmed:
            with self.lock:
                self.slam_confidence = max(self.slam_confidence, min(1.0, best_ov + 0.30))
                self.consecutive_rejects = 0
                self.mismatch_reason = ""
        return {
            "confirmed": confirmed,
            "base_overlap": round(base_ov, 3),
            "overlap": round(best_ov, 3),
            "dx": round(corr_dx, 3),
            "dy": round(corr_dy, 3),
            "dyaw_deg": round(corr_dyaw_deg, 2),
        }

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
        imu = self.imu.latest()
        imu_online = imu is not None and bool(imu.get("online"))
        xyz_raw = pts_xyzi[:, :3].astype(np.float64)
        # Gravity-level the sweep with Go2's live IMU roll & pitch so floor stays horizontal
        if imu_online:
            xyz_full = level_points_by_imu(xyz_raw, imu["roll"], imu["pitch"])
        else:
            xyz_full = xyz_raw
        intensities = pts_xyzi[:, 3]
        # Subsample to ~4,500 leveled points for crisp <8 ms KISS-ICP registration (0 dropped sweeps)
        step_sub = max(1, xyz_full.shape[0] // 4500)
        xyz_icp = xyz_full[::step_sub]
        ts_icp = np.zeros(xyz_icp.shape[0], dtype=np.float64)
        bgr, _, _, _ = self.camera.latest()

        # Compact 2D wall slice (z in [0.05, 1.6] m, <= 12 m) for sharp overlap checks
        obs_m = (xyz_full[:, 2] >= 0.05) & (xyz_full[:, 2] <= 1.60) & (np.hypot(xyz_full[:, 0], xyz_full[:, 1]) <= MAX_MAP_RANGE_M)
        obs_all = xyz_full[obs_m, :2]
        obs_sample = obs_all[::max(1, obs_all.shape[0] // 200)] if obs_all.shape[0] > 0 else np.empty((0, 2), dtype=np.float64)
        with self.map_lock:
            coarse_hits = self.coarse_hits
            voxel_count = len(self.voxels)
        coarse_grid_ref = self.coarse_grid

        with self.lock:
            self.last_leveled_obs = obs_sample
            prev_pose = self.pose.copy()
            prev_x, prev_y = float(prev_pose[0, 3]), float(prev_pose[1, 3])
            prev_yaw = rot_to_yaw(prev_pose[:3, :3])
            prev_time = self.last_scan_time

            self.slam.register_frame(xyz_icp, ts_icp)
            cand_pose = self.slam.last_pose.copy()

            now = time.time()
            dt = max(0.05, now - prev_time) if prev_time > 0 else 0.1
            cand_x, cand_y = float(cand_pose[0, 3]), float(cand_pose[1, 3])
            cand_yaw = rot_to_yaw(cand_pose[:3, :3])
            step_d = math.hypot(cand_x - prev_x, cand_y - prev_y)
            icp_dyaw = wrap_angle(cand_yaw - prev_yaw)
            dyaw_deg = abs(math.degrees(icp_dyaw))

            # Cross-check against Go2 live IMU yaw delta + leg odometry step
            imu_dyaw = 0.0
            imu_dyaw_deg = 0.0
            gyro_err_deg = 0.0
            odom_step = 0.0
            odom_err_m = 0.0
            if imu_online:
                cur_imu_yaw = float(imu["yaw"])
                cur_imu_xy = (float(imu["px"]), float(imu["py"]))
                if self.imu_yaw_origin is None:
                    self.imu_yaw_origin = wrap_angle(cur_imu_yaw - prev_yaw)
                if self.prev_imu_yaw is not None:
                    imu_dyaw = wrap_angle(cur_imu_yaw - self.prev_imu_yaw)
                    imu_dyaw_deg = abs(math.degrees(imu_dyaw))
                    gyro_err_deg = abs(math.degrees(wrap_angle(icp_dyaw - imu_dyaw)))
                if self.prev_imu_xy is not None:
                    odom_step = math.hypot(cur_imu_xy[0] - self.prev_imu_xy[0], cur_imu_xy[1] - self.prev_imu_xy[1])
                    odom_err_m = abs(step_d - odom_step)
                self.prev_imu_yaw = cur_imu_yaw
                self.prev_imu_xy = cur_imu_xy

            map_overlap = self._compute_map_overlap(obs_sample, cand_x, cand_y, cand_yaw, coarse_grid_ref, coarse_hits)
            self.last_gyro_err_deg = round(gyro_err_deg, 2)
            self.last_odom_err_m = round(odom_err_m, 3)
            self.last_map_overlap = round(map_overlap, 3)

            # Velocity-scaled sanity bounds: tolerate occasional dt > 0.1 s without freezing pose
            max_step_m = max(MAX_SLAM_STEP_M, min(0.85, 2.0 * dt))
            max_dyaw_deg = max(MAX_SLAM_STEP_DEG, min(60.0, 140.0 * dt))
            max_gyro_err_deg = max(10.0, min(35.0, 45.0 * dt))
            reject_reason = ""
            if self.scans_published > 3:
                if step_d > max_step_m:
                    reject_reason = f"icp_jump:{step_d:.2f}m"
                elif dyaw_deg > max_dyaw_deg:
                    reject_reason = f"icp_spin:{dyaw_deg:.1f}deg"
                elif imu_online and gyro_err_deg > max_gyro_err_deg:
                    reject_reason = f"gyro_mismatch:{gyro_err_deg:.1f}deg"

            if reject_reason:
                self.slam_rejected += 1
                self.consecutive_rejects += 1
                self.mismatch_reason = reject_reason
                self.slam_confidence = max(0.10, self.slam_confidence - 0.25)
                # Fall back cleanly to IMU yaw + planar pose so ICP re-seeds without spinning
                cur_yaw = wrap_angle(prev_yaw + imu_dyaw) if imu_online else prev_yaw
                pose = make_planar_pose(prev_x, prev_y, cur_yaw)
                self.pose = pose
                if hasattr(self.slam, "last_pose"):
                    self.slam.last_pose = pose.copy()
                if hasattr(self.slam, "last_delta"):
                    self.slam.last_delta = np.eye(4, dtype=np.float64)
                self.last_linear_speed = 0.0
                self.last_angular_speed = abs(imu_dyaw) / dt if imu_online else 0.0
            elif step_d < STATIONARY_DIST_M and dyaw_deg < STATIONARY_YAW_DEG and (not imu_online or (imu_dyaw_deg < 0.8 and odom_step < 0.01)):
                # Stationary deadband: lock pose and reset KISS-ICP velocity state
                pose = prev_pose
                cur_yaw = prev_yaw
                if hasattr(self.slam, "last_pose"):
                    self.slam.last_pose = prev_pose.copy()
                if hasattr(self.slam, "last_delta"):
                    self.slam.last_delta = np.eye(4, dtype=np.float64)
                self.last_linear_speed = 0.0
                self.last_angular_speed = 0.0
                self.consecutive_rejects = 0
                if map_overlap >= 0.55:
                    self.slam_confidence = min(1.0, self.slam_confidence + 0.04)
                    if self.slam_confidence >= 0.75:
                        self.mismatch_reason = ""
            else:
                # Anchor yaw softly to Go2's absolute gyro heading (never accumulates rotational wall drift!)
                if imu_online and self.imu_yaw_origin is not None:
                    abs_gyro_yaw = wrap_angle(float(imu["yaw"]) - self.imu_yaw_origin)
                    cur_yaw = wrap_angle(cand_yaw + 0.45 * wrap_angle(abs_gyro_yaw - cand_yaw))
                else:
                    cur_yaw = cand_yaw
                pose = make_planar_pose(cand_x, cand_y, cur_yaw)
                self.pose = pose
                if hasattr(self.slam, "last_pose"):
                    self.slam.last_pose = pose.copy()
                self.last_linear_speed = step_d / dt
                self.last_angular_speed = abs(wrap_angle(cur_yaw - prev_yaw)) / dt
                self.distance_traveled += step_d
                self.consecutive_rejects = 0
                if map_overlap < 0.34 and coarse_hits > 600:
                    self.slam_confidence = max(0.20, self.slam_confidence - 0.10)
                    self.mismatch_reason = f"low_map_overlap:{map_overlap:.2f}"
                elif coarse_hits <= 600 or map_overlap >= 0.42:
                    self.slam_confidence = min(1.0, self.slam_confidence + 0.05)
                    if self.slam_confidence >= 0.75:
                        self.mismatch_reason = ""
                self.trajectory.append([round(cand_x, 3), round(cand_y, 3), 0.0])
                if len(self.trajectory) > 4000:
                    self.trajectory = self.trajectory[-4000:]

            world_pts = (xyz_full @ pose[:3, :3].T) + pose[:3, 3]

            # Queue to background MapBuilder ONLY when SLAM confidence & wall overlap are crisp (never paint doubled walls)
            need_map_insert = self.last_map_insert_pose is None or (now - self.last_map_insert_time >= 2.0)
            if not need_map_insert and self.last_map_insert_pose is not None:
                md = float(np.linalg.norm(pose[:3, 3] - self.last_map_insert_pose[:3, 3]))
                my = abs(math.degrees(wrap_angle(cur_yaw - rot_to_yaw(self.last_map_insert_pose[:3, :3]))))
                if md >= 0.06 or my >= 4.0:
                    need_map_insert = True
            overlap_ok = (coarse_hits < 400) or (map_overlap >= 0.38)
            if need_map_insert and self.slam_confidence >= 0.72 and self.consecutive_rejects == 0 and overlap_ok:
                if self._map_queue.full():
                    try:
                        self._map_queue.get_nowait()
                    except queue.Empty:
                        pass
                try:
                    self._map_queue.put_nowait((world_pts, xyz_full, intensities, bgr))
                    self.last_map_insert_pose = pose.copy()
                    self.last_map_insert_time = now
                except queue.Full:
                    pass

            # Blur-free keyframe gating (only save when confident & slow)
            low_blur = self.last_linear_speed < 0.18 and self.last_angular_speed < 0.25
            if (low_blur and self.slam_confidence >= 0.70) or len(self.keyframes) == 0:
                self._save_keyframe_locked(pose, force=(len(self.keyframes) == 0))

            slam_health = {
                "confidence": round(self.slam_confidence, 3),
                "gyro_err_deg": self.last_gyro_err_deg,
                "odom_err_m": self.last_odom_err_m,
                "map_overlap": self.last_map_overlap,
                "consecutive_rejects": self.consecutive_rejects,
                "mismatch_reason": self.mismatch_reason,
                "imu_online": imu_online,
                "imu_yaw": float(imu["yaw"]) if imu_online else None,
            }

            self.scans_published += 1
            self.last_scan_time = now
            self.last_rpm = rpm
            self.last_points_count = int(pts_xyzi.shape[0])
            self.last_slam_ms = round((time.monotonic() - t0) * 1000.0, 1)
            r = np.linalg.norm(xyz_full, axis=1)
            self.last_stats = {
                "slam_engine": "kiss-icp-imu-planar",
                "slam_ms": self.last_slam_ms,
                "slam_rejected": self.slam_rejected,
                "slam_health": slam_health,
                "sweeps_dropped": self.collector.sweeps_dropped,
                "yaw_offset_deg": round(self.collector.yaw_offset_deg, 1),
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
                "map_voxels": voxel_count,
                "distance_traveled_m": round(self.distance_traveled, 3),
                "keyframes_captured": len(self.keyframes),
                "camera_online": self.camera.online,
                "camera_device": self.camera.device,
                "camera_resolution": [self.camera.width, self.camera.height],
                "imu": self.imu.status(),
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

        self.explorer.ingest_scan(xyz_full, world_pts, float(pose[0, 3]), float(pose[1, 3]), cur_yaw, slam_health)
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
        with self.map_lock:
            return self.cached_map_xyzi.copy()

    def export_ply_bytes(self) -> bytes:
        with self.map_lock:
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

    def export_capture_tar_gz(self) -> Path:
        """Write capture tar.gz cleanly to disk (never buffers 20+ MB in RAM)."""
        ply_bytes = self.export_ply_bytes()
        (self.capture_dir / "points3d.ply").write_bytes(ply_bytes)
        tmp_tar = DATA_DIR / "go2_3dgs_capture.tar.gz"
        with tarfile.open(tmp_tar, mode="w:gz", compresslevel=3) as tar:
            for item in sorted(self.capture_dir.rglob("*")):
                if item.is_file():
                    tar.add(item, arcname=str(item.relative_to(self.capture_dir)))
        return tmp_tar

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
        with self.map_lock:
            pts = list(self.cached_map_preview)
        with self.lock:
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
                tar_path = state.export_capture_tar_gz()
                size = tar_path.stat().st_size
                self.send_response(200)
                self.send_header("Content-Type", "application/gzip")
                self.send_header("Content-Length", str(size))
                self.send_header("Content-Disposition", 'attachment; filename="go2_3dgs_capture.tar.gz"')
                self.end_headers()
                with tar_path.open("rb") as fh:
                    shutil.copyfileobj(fh, self.wfile, length=65536)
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
            elif path == "/explore/stand":
                res = state.explorer.driver.stand_up()
                self._send(200, "application/json", json.dumps(res, indent=2).encode())
            elif path == "/explore/nudge":
                req = json.loads(body.decode() or "{}")
                res = state.explorer.nudge(
                    vx=float(req.get("vx", -0.52)),
                    vy=float(req.get("vy", 0.0)),
                    wz=float(req.get("wz", 0.0)),
                    duration_s=float(req.get("duration_s", 1.0)),
                )
                self._send(200, "application/json", json.dumps(res, indent=2).encode())
            elif path == "/calibrate/yaw":
                req = json.loads(body.decode() or "{}")
                deg = state.collector.set_yaw_offset_deg(float(req.get("yaw_offset_deg", 0.0)))
                state.reset()
                self._send(200, "application/json", json.dumps({"yaw_offset_deg": deg, "reset": True}).encode())
            elif path == "/slam/relocalize":
                res = state.relocalize_against_map()
                self._send(200, "application/json", json.dumps(res, indent=2).encode())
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
    imu = ImuOdomClient(iface=os.environ.get("GO2_IFACE", "enP8p1s0"))
    twin = TwinBridge(TWIN_ENDPOINT_INIT)
    state = SlamWorldState(calib_source, elevs, camera, twin, collector, imu)
    http_server = start_http_server(state, HTTP_PORT)

    rclpy.init()
    node = HesaiSlamNode(state)
    print(f"[hesai] Dedicated UDP collector + IMU-fused planar KISS-ICP SLAM active on :{HESAI_UDP_PORT}", flush=True)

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
        state.stop()
        imu.stop()
        collector.stop()
        camera.stop()
        http_server.shutdown()
        node.destroy_node()
        rclpy.shutdown()


if __name__ == "__main__":
    main()
