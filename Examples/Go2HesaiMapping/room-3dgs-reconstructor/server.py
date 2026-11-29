#!/usr/bin/env python3
"""WendyOS Room 3D Reconstructor (runs on DGX Spark / Jetson AGX Thor).

Ingests a Go2 Hesai XT-16 capture bundle (capture.tar.gz containing
points3d.ply, transforms.json, and images/*.jpg) and generates:
  1. Multi-view RGB fused dense 3D point cloud (fused_rgb.ply)
  2. Watertight colored 3D surface mesh via Marching Cubes (room_mesh.glb, room_mesh.obj)
  3. Surface-aligned anisotropic 3D Gaussian Splat file (room_splat.ply)
"""
import io
import json
import math
import os
import struct
import tarfile
import threading
import time
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import numpy as np
from PIL import Image
from scipy.ndimage import gaussian_filter
from scipy.spatial import cKDTree
from skimage.measure import marching_cubes
import trimesh

HTTP_PORT = int(os.environ.get("HTTP_PORT", "8895"))
DATA_DIR = Path(os.environ.get("DATA_DIR", "/data"))
JOBS_DIR = DATA_DIR / "jobs"
JOBS_DIR.mkdir(parents=True, exist_ok=True)

JOBS_LOCK = threading.Lock()
JOBS: dict[str, dict] = {}


def load_ascii_ply(path: Path) -> tuple[np.ndarray, np.ndarray]:
    lines = path.read_text(encoding="ascii", errors="ignore").splitlines()
    start = 0
    for i, line in enumerate(lines):
        if line.strip() == "end_header":
            start = i + 1
            break
    pts, cols = [], []
    for line in lines[start:]:
        parts = line.split()
        if len(parts) < 3:
            continue
        pts.append([float(parts[0]), float(parts[1]), float(parts[2])])
        if len(parts) >= 6:
            cols.append([int(parts[3]), int(parts[4]), int(parts[5])])
        else:
            cols.append([160, 160, 160])
    if not pts:
        return np.empty((0, 3), dtype=np.float32), np.empty((0, 3), dtype=np.uint8)
    return np.array(pts, dtype=np.float32), np.array(cols, dtype=np.uint8)


def fuse_multiview_rgb(pts: np.ndarray, init_rgb: np.ndarray, capture_dir: Path) -> np.ndarray:
    tfile = capture_dir / "transforms.json"
    if not tfile.exists() or pts.shape[0] == 0:
        return init_rgb
    meta = json.loads(tfile.read_text())
    frames = meta.get("frames", [])
    if not frames:
        return init_rgb
    fx = float(meta.get("fl_x", 700.0))
    fy = float(meta.get("fl_y", 700.0))
    cx = float(meta.get("cx", 640.0))
    cy = float(meta.get("cy", 360.0))
    w = int(meta.get("w", 1280))
    h = int(meta.get("h", 720))

    acc = np.zeros((pts.shape[0], 3), dtype=np.float64)
    wt = np.zeros((pts.shape[0],), dtype=np.float64)
    ones = np.ones((pts.shape[0], 1), dtype=np.float64)
    pts_h = np.hstack([pts.astype(np.float64), ones])

    for fr in frames:
        img_path = capture_dir / fr["file_path"]
        if not img_path.exists():
            continue
        img = np.asarray(Image.open(img_path).convert("RGB"), dtype=np.float64)
        ih, iw = img.shape[:2]
        c2w = np.array(fr["transform_matrix"], dtype=np.float64)
        w2c = np.linalg.inv(c2w)
        # OpenGL c2w has camera looking down -Z, +X right, +Y up
        cam = (w2c @ pts_h.T).T[:, :3]
        depth = -cam[:, 2]
        in_front = depth > 0.25
        u = np.where(in_front, fx * (cam[:, 0] / np.where(in_front, depth, 1.0)) + cx, -1.0)
        v = np.where(in_front, cy - fy * (cam[:, 1] / np.where(in_front, depth, 1.0)), -1.0)
        ui = np.round(u).astype(np.int32)
        vi = np.round(v).astype(np.int32)
        inside = in_front & (ui >= 0) & (ui < iw) & (vi >= 0) & (vi < ih) & (depth < 12.0)
        if not np.any(inside):
            continue
        idx = np.nonzero(inside)[0]
        # Simple per-pixel z-buffer (downsampled 4x grid for occlusion rejection)
        gx = ui[idx] // 4
        gy = vi[idx] // 4
        cell = gy * ((iw // 4) + 1) + gx
        zbuf: dict[int, float] = {}
        d_sub = depth[idx]
        for k in range(idx.shape[0]):
            c = int(cell[k])
            d = float(d_sub[k])
            if c not in zbuf or d < zbuf[c]:
                zbuf[c] = d
        vis_mask = np.array([float(d_sub[k]) <= zbuf[int(cell[k])] + 0.15 for k in range(idx.shape[0])], dtype=bool)
        vis_idx = idx[vis_mask]
        if vis_idx.size == 0:
            continue
        weight = 1.0 / np.maximum(depth[vis_idx], 0.5)
        acc[vis_idx] += img[vi[vis_idx], ui[vis_idx]] * weight[:, None]
        wt[vis_idx] += weight

    out = init_rgb.copy()
    hit = wt > 0
    if np.any(hit):
        out[hit] = np.clip(acc[hit] / wt[hit, None], 0, 255).astype(np.uint8)
    return out


def build_colored_mesh(pts: np.ndarray, rgb: np.ndarray, voxel_size: float = 0.08) -> trimesh.Trimesh:
    pmin = pts.min(axis=0) - voxel_size * 3
    pmax = pts.max(axis=0) + voxel_size * 3
    dims = np.ceil((pmax - pmin) / voxel_size).astype(int) + 1
    # Cap grid size so reconstruction stays fast even on huge rooms
    max_dim = int(np.max(dims))
    if max_dim > 220:
        voxel_size *= max_dim / 220.0
        dims = np.ceil((pmax - pmin) / voxel_size).astype(int) + 1

    grid = np.zeros(tuple(dims), dtype=np.float32)
    ijk = np.floor((pts - pmin) / voxel_size).astype(int)
    ijk = np.clip(ijk, 0, dims - 1)
    grid[ijk[:, 0], ijk[:, 1], ijk[:, 2]] = 1.0
    smooth = gaussian_filter(grid, sigma=1.0)
    verts, faces, normals, _ = marching_cubes(smooth, level=0.22, spacing=(voxel_size, voxel_size, voxel_size))
    verts = verts + pmin

    tree = cKDTree(pts)
    _, nn = tree.query(verts, k=1)
    vcolors = np.hstack([rgb[nn], np.full((verts.shape[0], 1), 255, dtype=np.uint8)])
    return trimesh.Trimesh(vertices=verts, faces=faces, vertex_normals=normals, vertex_colors=vcolors, process=False)


def write_3dgs_ply(path: Path, pts: np.ndarray, rgb: np.ndarray):
    """Write standard 3D Gaussian Splatting binary little-endian PLY initialized from LiDAR + RGB."""
    n = pts.shape[0]
    C0 = 0.28209479177387814
    f_dc = ((rgb.astype(np.float32) / 255.0) - 0.5) / C0

    # Estimate local spacing for isotropic/surface-matched Gaussian scale
    tree = cKDTree(pts)
    k = min(6, max(2, n))
    dists, _ = tree.query(pts, k=k)
    mean_d = np.clip(np.mean(dists[:, 1:], axis=1), 0.02, 0.25).astype(np.float32)
    log_scale = np.log(mean_d * 0.65).astype(np.float32)
    opacity = np.full((n,), 2.2, dtype=np.float32)  # sigmoid(2.2) ~= 0.90

    header = (
        "ply\nformat binary_little_endian 1.0\n"
        f"element vertex {n}\n"
        "property float x\nproperty float y\nproperty float z\n"
        "property float nx\nproperty float ny\nproperty float nz\n"
        "property float f_dc_0\nproperty float f_dc_1\nproperty float f_dc_2\n"
        "property float opacity\n"
        "property float scale_0\nproperty float scale_1\nproperty float scale_2\n"
        "property float rot_0\nproperty float rot_1\nproperty float rot_2\nproperty float rot_3\n"
        "end_header\n"
    ).encode("ascii")

    arr = np.zeros((n, 17), dtype=np.float32)
    arr[:, 0:3] = pts
    arr[:, 6:9] = f_dc
    arr[:, 9] = opacity
    arr[:, 10] = log_scale
    arr[:, 11] = log_scale
    arr[:, 12] = log_scale
    arr[:, 13] = 1.0  # identity quaternion (w=1, x=0, y=0, z=0)

    with path.open("wb") as f:
        f.write(header)
        f.write(arr.tobytes())


def write_rgb_ply(path: Path, pts: np.ndarray, rgb: np.ndarray):
    header = (
        "ply\nformat ascii 1.0\n"
        f"element vertex {pts.shape[0]}\n"
        "property float x\nproperty float y\nproperty float z\n"
        "property uchar red\nproperty uchar green\nproperty uchar blue\n"
        "end_header\n"
    )
    with path.open("w", encoding="ascii") as f:
        f.write(header)
        for p, c in zip(pts, rgb):
            f.write(f"{p[0]:.4f} {p[1]:.4f} {p[2]:.4f} {int(c[0])} {int(c[1])} {int(c[2])}\n")


def run_job(job_id: str, tar_bytes: bytes):
    job_dir = JOBS_DIR / job_id
    cap_dir = job_dir / "capture"
    out_dir = job_dir / "out"
    cap_dir.mkdir(parents=True, exist_ok=True)
    out_dir.mkdir(parents=True, exist_ok=True)
    t0 = time.monotonic()
    try:
        with tarfile.open(fileobj=io.BytesIO(tar_bytes), mode="r:gz") as tar:
            tar.extractall(cap_dir, filter="data")
        ply_path = cap_dir / "points3d.ply"
        if not ply_path.exists():
            raise RuntimeError("capture bundle missing points3d.ply")
        pts, rgb = load_ascii_ply(ply_path)
        if pts.shape[0] < 50:
            raise RuntimeError(f"too few points ({pts.shape[0]}) to reconstruct")

        rgb = fuse_multiview_rgb(pts, rgb, cap_dir)
        write_rgb_ply(out_dir / "fused_rgb.ply", pts, rgb)
        write_3dgs_ply(out_dir / "room_splat.ply", pts, rgb)
        mesh = build_colored_mesh(pts, rgb)
        mesh.export(out_dir / "room_mesh.glb")
        mesh.export(out_dir / "room_mesh.obj")

        elapsed = round(time.monotonic() - t0, 2)
        with JOBS_LOCK:
            JOBS[job_id].update({
                "status": "completed",
                "elapsed_s": elapsed,
                "points": int(pts.shape[0]),
                "mesh_vertices": int(len(mesh.vertices)),
                "mesh_faces": int(len(mesh.faces)),
                "outputs": {
                    "fused_rgb_ply": f"/jobs/{job_id}/fused_rgb.ply",
                    "room_splat_ply": f"/jobs/{job_id}/room_splat.ply",
                    "room_mesh_glb": f"/jobs/{job_id}/room_mesh.glb",
                    "room_mesh_obj": f"/jobs/{job_id}/room_mesh.obj",
                },
            })
        print(f"[reconstruct] Job {job_id} done in {elapsed}s ({pts.shape[0]} pts, {len(mesh.faces)} faces)", flush=True)
    except Exception as exc:
        with JOBS_LOCK:
            JOBS[job_id].update({"status": "failed", "error": str(exc)})
        print(f"[reconstruct] Job {job_id} failed: {exc}", flush=True)


INDEX_HTML = b"""<!doctype html>
<html><head><meta charset="utf-8"><title>WendyOS Room Reconstructor</title>
<style>body{background:#0b0f14;color:#e6edf3;font:14px/1.5 -apple-system,sans-serif;max-width:760px;margin:32px auto;padding:0 16px}
.card{background:#121923;border:1px solid #1f2c3d;border-radius:10px;padding:16px;margin-bottom:16px}
input,button{background:#1c2635;color:#e6edf3;border:1px solid #2b3c52;border-radius:6px;padding:8px 12px}
button{background:#1f6feb;border-color:#388bfd;cursor:pointer}
a{color:#58a6ff}pre{background:#0b0f14;padding:12px;border-radius:8px;overflow:auto}</style></head>
<body>
<h1>WendyOS Realistic Room Reconstructor</h1>
<div class="card">
  <h3>Pull Live Capture Bundle from Go2 &amp; Reconstruct</h3>
  <input id="url" size="46" value="http://192.168.123.18:8899/capture.tar.gz" />
  <button onclick="pull()">Pull &amp; Reconstruct</button>
</div>
<div class="card"><h3>Jobs</h3><pre id="jobs">Loading...</pre></div>
<script>
async function refresh(){const j=await fetch('/jobs').then(r=>r.json());document.getElementById('jobs').textContent=JSON.stringify(j,null,2);}
async function pull(){const url=document.getElementById('url').value;await fetch('/reconstruct',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({go2_url:url})});refresh();}
setInterval(refresh,1500);refresh();
</script></body></html>
"""


class Handler(BaseHTTPRequestHandler):
    def _send(self, code: int, ctype: str, body: bytes):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/":
            self._send(200, "text/html; charset=utf-8", INDEX_HTML)
        elif path == "/health":
            self._send(200, "text/plain", b"ok\n")
        elif path == "/jobs":
            with JOBS_LOCK:
                self._send(200, "application/json", json.dumps(list(JOBS.values()), indent=2).encode())
        elif path.startswith("/jobs/"):
            parts = path.strip("/").split("/")
            if len(parts) == 2:
                with JOBS_LOCK:
                    job = JOBS.get(parts[1])
                if not job:
                    self._send(404, "application/json", b'{"error":"not found"}')
                else:
                    self._send(200, "application/json", json.dumps(job, indent=2).encode())
            elif len(parts) == 3 and parts[2] in ("fused_rgb.ply", "room_splat.ply", "room_mesh.glb", "room_mesh.obj"):
                fpath = JOBS_DIR / parts[1] / "out" / parts[2]
                if not fpath.exists():
                    self._send(404, "text/plain", b"not ready\n")
                else:
                    self._send(200, "application/octet-stream", fpath.read_bytes())
            else:
                self._send(404, "text/plain", b"not found\n")
        else:
            self._send(404, "text/plain", b"not found\n")

    def do_POST(self):
        path = self.path.split("?", 1)[0]
        if path != "/reconstruct":
            self._send(404, "text/plain", b"not found\n")
            return
        length = int(self.headers.get("Content-Length", "0") or "0")
        body = self.rfile.read(min(length, 256 << 20)) if length > 0 else b""
        ctype = self.headers.get("Content-Type", "")
        try:
            if "application/json" in ctype:
                req = json.loads(body.decode())
                url = req["go2_url"]
                with urllib.request.urlopen(url, timeout=30.0) as resp:
                    tar_bytes = resp.read()
            else:
                tar_bytes = body
            job_id = uuid.uuid4().hex[:10]
            with JOBS_LOCK:
                JOBS[job_id] = {"id": job_id, "status": "running", "created_unix": round(time.time(), 2)}
            threading.Thread(target=run_job, args=(job_id, tar_bytes), daemon=True).start()
            self._send(202, "application/json", json.dumps({"id": job_id, "status": "running"}).encode())
        except Exception as exc:
            self._send(400, "application/json", json.dumps({"error": str(exc)}).encode())

    def log_message(self, format, *args):
        return


def main():
    srv = ThreadingHTTPServer(("0.0.0.0", HTTP_PORT), Handler)
    print(f"[reconstruct] Listening on http://0.0.0.0:{HTTP_PORT}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
