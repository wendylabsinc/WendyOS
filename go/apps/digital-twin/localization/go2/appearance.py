"""Estimate a stationary Go2's pose from captured scan colors and front-camera JPEGs."""

import argparse
import ctypes
import hashlib
import itertools
import json
import math
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import subprocess
import sys
import tempfile

import cv2
import numpy as np
from scipy.optimize import minimize

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parents[1] / "room-perception"))
from site_archive import MAX_MODEL, SiteArchive

# Go2CameraProfile, front 720p. Brown-Conrady, community preset.
PRESET = [864.39938, 863.73849, 639.19798, 373.28118, -.354630, .102054, -.001614, -.001249, 0]
MOUNT = np.array([.00003, -.04297, .32715])  # right, down, forward, metres


def z_up(xyz):
    return np.column_stack((xyz[:, 0], -xyz[:, 2], xyz[:, 1]))


def degrees_delta(a, b):
    return (a - b + 180) % 360 - 180


class Scan:
    def __init__(self, preview_path, model_path, camera_height):
        preview = json.loads(preview_path.read_text())
        if model_path.stat().st_size > MAX_MODEL:
            raise ValueError("room model exceeds import limit")
        model = model_path.read_bytes()
        if hashlib.sha256(model).hexdigest() != preview["model_sha256"]:
            raise ValueError("room preview and model have different SHA-256 digests")
        packed = SiteArchive.read_gaussians(model)
        if not packed:
            raise ValueError("room scan has no captured appearance")
        dtype = [("xyz", "<f4", (3,)), ("normal", "<i2", (3,)), ("sigma", "<u2"), ("color", "u1", (4,))]
        splats = np.frombuffer(packed, dtype=dtype)
        self.cloud = np.ascontiguousarray(np.column_stack((
            z_up(splats["xyz"]), z_up(splats["normal"] / 32767),
            splats["sigma"] / 10000, splats["color"][:, [2, 1, 0]]
        )), dtype=np.float32)
        self.revision = preview["model_revision"]
        self.room_id = preview["site_id"]
        floors = [m for m in preview["meshes"] if m["category"].lower() == "floor"]
        if len(floors) != 1:
            raise ValueError("appearance search requires one scanned floor")
        floor = floors[0]
        vertices = np.float32(floor["vertices"])
        self.floor_z = float(vertices[:, 2].max())
        self.triangles = [vertices[tri, :2].copy() for tri in floor["triangles"]
                          if vertices[tri, 2].min() > self.floor_z - .025]
        walls = [np.float32(m["vertices"])[:, :2].copy() for m in preview["meshes"]
                 if m["category"].lower() == "wall"]
        rects = [cv2.minAreaRect(wall) for wall in walls]
        if not rects or not self.triangles:
            raise ValueError("room needs scanned walls and an upper floor surface")
        _, (sx, sy), angle = max(rects, key=lambda rect: max(rect[1]))
        self.axis = (angle + (90 if sy > sx else 0)) % 180
        rad = math.radians(self.axis)
        self.forward = np.array([math.cos(rad), math.sin(rad)])
        self.right = np.array([math.sin(rad), -math.cos(rad)])
        self.uv = np.column_stack([self.forward, self.right])
        floor_uv = vertices[:, :2] @ self.uv
        self.bounds = (floor_uv.min(axis=0), floor_uv.max(axis=0))
        self.obstacles = []
        for mesh in preview["meshes"]:
            if mesh["category"].lower() in {"floor", "door"}:
                continue
            points = np.float32(mesh["vertices"])
            if points[:, 2].min() < self.floor_z + camera_height < points[:, 2].max():
                self.obstacles.append(cv2.convexHull(points[:, :2].copy()))

    def accessible(self, xy):
        point = tuple(map(float, xy))
        return (any(cv2.pointPolygonTest(tri, point, False) >= 0 for tri in self.triangles)
                and all(cv2.pointPolygonTest(poly, point, False) < 0 for poly in self.obstacles))

    def poses(self, camera_height, lines):
        lo, hi = self.bounds
        for along, across in itertools.product(np.arange(lo[0] + .18, hi[0], .38),
                                               np.arange(lo[1] + .18, hi[1], .36)):
            xy = self.uv @ [along, across]
            if self.accessible(xy):
                for yaw in range(-180, 180, 12):
                    yield [*xy, self.axis + yaw, camera_height, 3.]
                if lines:
                    for yaw in range(-180, 180, 90):
                        yield [*xy, self.axis + yaw + lines[0], camera_height, lines[1]]


def load_renderer(directory):
    library = Path(directory) / "appearance.so"
    subprocess.run(["c++", "-std=c++14", "-O3", "-shared", "-fPIC",
                    str(HERE / "appearance_render.cpp"), "-o", str(library)], check=True)
    lib = ctypes.CDLL(str(library)).render
    ptr = np.ctypeslib.ndpointer(np.float32, flags="C_CONTIGUOUS")
    lib.argtypes = [ptr, ctypes.c_int, ptr, ctypes.c_int, ctypes.c_int, ctypes.c_float, ptr, ptr]
    lib.restype = None
    return lib


class View:
    def __init__(self, scan, renderer, frame, lens, width, roll=0):
        self.scan, self.renderer = scan, renderer
        self.width, self.height = width, width * 9 // 16
        shape = self.width, self.height
        self.focal = .66 * width
        self.center = (np.array(shape) - 1) / 2
        native = np.array([[lens[0], 0, lens[2]], [0, lens[1], lens[3]], [0, 0, 1.]])
        rect = np.array([[self.focal, 0, self.center[0]], [0, self.focal, self.center[1]], [0, 0, 1.]])
        mx, my = cv2.initUndistortRectifyMap(native, np.array(lens[4:]), np.eye(3), rect, shape, cv2.CV_32FC1)
        self.image = cv2.remap(frame, mx, my, cv2.INTER_LINEAR)
        if roll:
            rotation = cv2.getRotationMatrix2D(tuple(self.center), roll, 1.)
            self.image = cv2.warpAffine(self.image, rotation, shape, borderMode=cv2.BORDER_REPLICATE)
        self.target = self.tiles(self.image)

    @staticmethod
    def tiles(image):
        return cv2.cvtColor(cv2.resize(image, (24, 14), interpolation=cv2.INTER_AREA),
                            cv2.COLOR_BGR2LAB).astype(float)

    def render(self, pose):
        x, y, yaw, height, pitch = pose
        camera = np.float32([x, y, self.scan.floor_z + height, np.deg2rad(yaw), np.deg2rad(pitch)])
        rgba = np.empty((self.height, self.width, 4), dtype=np.float32)
        depth = np.empty(rgba.shape[:2], dtype=np.float32)
        self.renderer(self.scan.cloud, len(self.scan.cloud), camera, self.width, self.height,
                      self.focal, rgba, depth)
        return rgba[:, :, :3].astype(np.uint8), (depth < 1e5).astype(np.float32)

    def score(self, pose):
        image, mask = self.render(pose)
        weights = cv2.resize(mask, (24, 14), interpolation=cv2.INTER_AREA)
        valid = weights > .7
        if valid.mean() < .55:
            return 10.
        mean = cv2.resize(image.astype(np.float32), (24, 14), interpolation=cv2.INTER_AREA)
        mean /= np.maximum(weights[:, :, None], .001)
        source = cv2.cvtColor(np.uint8(np.clip(mean, 0, 255)), cv2.COLOR_BGR2LAB).astype(float)[valid]
        target = self.target[valid]
        def standardized(values):
            return (values - np.median(values)) / (np.std(values) + 3.)
        brightness = standardized(source[:, 0]) - standardized(target[:, 0])
        color = source[:, 1:] - target[:, 1:]
        return float(np.mean(np.minimum(abs(brightness), 1.6))
                     + .012 * np.mean(np.minimum(abs(color - np.median(color, axis=0)), 10))
                     + .13 * (1 - valid.mean()))

    def vanishing(self):
        # A Manhattan aisle supplies a horizontal vanishing point independent
        # of its texture. Test that direction only after the global pose search.
        lines = cv2.createLineSegmentDetector(0).detect(cv2.cvtColor(self.image, cv2.COLOR_BGR2GRAY))[0]
        if lines is None:
            return None
        a, b = lines[:, 0, :2], lines[:, 0, 2:]
        length = np.linalg.norm(a - b, axis=1)
        middle = (a + b) / 2
        vertical = (length > .023 * self.width) & (abs((b - a)[:, 0]) < .075 * abs((b - a)[:, 1]))
        roll = 0.
        if vertical.sum() >= 5:
            directions = (b - a)[vertical]
            roll = float(np.degrees(np.median(np.arctan(-directions[:, 0] / directions[:, 1]))))
        keep = (length > .031 * self.width) & (np.linalg.norm(middle - self.center, axis=1) > self.width / 6)
        a, b, length = a[keep], b[keep], length[keep]
        if len(a) < 6:
            return None
        direction = (b - a) / length[:, None]
        perpendicular = np.column_stack((direction[:, 1], -direction[:, 0]))
        intercept = np.sum(a * perpendicular, axis=1)
        tolerance = .0052 * self.width
        def weight(point):
            return np.maximum(0, 1 - abs(perpendicular @ point - intercept) / tolerance)
        points = ([x, y] for x in np.arange(self.width * .39, self.width * .62, 2)
                  for y in np.arange(self.height * .41, self.height * .62, 2))
        point = max(points, key=lambda xy: np.dot(length, weight(xy)))
        support = weight(point) > .05
        if support.sum() < 7 or length @ weight(point) < self.width or np.ptp(direction[support, 1]) < .5:
            return None
        dx, dy = np.array(point) - self.center
        pitch = np.degrees(np.arctan2(dy, self.focal))
        delta = np.degrees(np.arctan2(dx * np.cos(np.radians(pitch)), self.focal))
        return float(delta), float(pitch), roll, int(support.sum())


def refine(view, initial, camera_height, angle=None):
    x, y, yaw, _, pitch = initial
    anchor = np.array([x, y, yaw, pitch])
    if angle:
        anchor[2:] = angle
    def objective(params):
        x1, y1, yaw1, pitch1 = params
        if (abs(pitch1) > 18 or np.linalg.norm(params[:2] - anchor[:2]) > .95
                or abs(yaw1 - anchor[2]) > 25 or not view.scan.accessible([x1, y1])):
            return 10.
        score = view.score([x1, y1, yaw1, camera_height, pitch1])
        if angle:
            score += .016 * (((yaw1 - angle[0]) / 2) ** 2 + ((pitch1 - angle[1]) / 1.5) ** 2)
        return score
    result = minimize(objective, anchor, method="Nelder-Mead", options={
        "initial_simplex": np.vstack([anchor, anchor + np.diag([.14, .14, 3., 1.6])]),
        "maxiter": 110,
    })
    x, y, yaw, pitch = result.x
    pose = [x, y, yaw, camera_height, pitch]
    return view.score(pose), pose


def distinct(a, b):
    return np.linalg.norm(np.array(a[:2]) - b[:2]) > .85 or abs(degrees_delta(a[2], b[2])) > 30


def solve(scan, frames, lens, camera_height, renderer):
    result = {"room_id": scan.room_id, "model_revision": scan.revision,
              "splats": len(scan.cloud), "frame_count": len(frames),
              "source": "room scan appearance / Go2 front camera", "qualified_for_navigation": False}
    for frame in frames:
        sample = cv2.resize(frame, (48, 27), interpolation=cv2.INTER_AREA)
        low, high = np.percentile(cv2.cvtColor(sample, cv2.COLOR_BGR2GRAY), [5, 95])
        if high - low < 18:
            return dict(result, status="insufficient_image_detail", global_poses=0)
    coarse = View(scan, renderer, frames[0], lens, 128)
    lines = View(scan, renderer, frames[0], lens, 960).vanishing()
    poses = list(scan.poses(camera_height, lines))
    if not poses:
        raise ValueError("no searchable floor cells")
    with ThreadPoolExecutor(5) as pool:
        ranked = sorted(zip(pool.map(coarse.score, poses), poses))
        seeds = []
        for score, pose in ranked:
            if all(math.dist(pose[:2], other[:2]) > .45 or abs(degrees_delta(pose[2], other[2])) > 14
                   for other in seeds):
                seeds.append(pose)
                if len(seeds) == 22:
                    break
        fine = View(scan, renderer, frames[0], lens, 224)
        def refine_seed(pose):
            angle = None
            if lines:
                axis = scan.axis + 90 * round((pose[2] - scan.axis) / 90)
                prediction = axis + lines[0]
                if abs(degrees_delta(pose[2], prediction)) <= 9:
                    angle = prediction, lines[1]
            return refine(fine, pose, camera_height, angle)
        candidates = sorted(pool.map(refine_seed, seeds))
    best_score, best = candidates[0]
    other = next(((s, p) for s, p in candidates[1:] if distinct(best, p)), None)
    result.update(global_poses=len(poses), global_best_cost=best_score,
                  alternate_place_cost=other[0] if other else None)
    if best_score > .45 or other is None or other[0] - best_score < .055:
        return dict(result, status="appearance_ambiguous")
    fits = []
    for frame in frames:
        lines = View(scan, renderer, frame, lens, 960).vanishing()
        angle, roll = None, 0.
        if lines:
            delta, pitch, roll, _ = lines
            wall = scan.axis + 90 * round((best[2] - scan.axis) / 90)
            if abs(degrees_delta(best[2], wall + delta)) < 9 and abs(best[4] - pitch) < 7:
                angle = wall + delta, pitch
        score, fit = refine(View(scan, renderer, frame, lens, 320, roll if angle else 0), best, camera_height, angle)
        fits.append((score, fit, roll if angle else 0, lines[-1] if angle else 0))
    med = np.median([f[1] for f in fits], axis=0)
    if any(f[0] > .45 or math.dist(f[1][:2], med[:2]) > .25
           or abs(degrees_delta(f[1][2], med[2])) > 6 for f in fits):
        return dict(result, status="frames_disagree")
    x, y, yaw, height, pitch = med
    cy, sy = math.cos(math.radians(yaw)), math.sin(math.radians(yaw))
    cp, sp = math.cos(math.radians(pitch)), math.sin(math.radians(pitch))
    right = np.array([sy, -cy, 0])
    down = np.array([sp * cy, sp * sy, -cp])
    forward = np.array([cp * cy, cp * sy, sp])
    roll = math.radians(float(np.median([f[2] for f in fits])))
    mount = np.column_stack([math.cos(roll)*right - math.sin(roll)*down,
                             math.sin(roll)*right + math.cos(roll)*down, forward]) @ MOUNT
    optical = np.array([x, y, scan.floor_z + height])
    return dict(result, status="appearance_candidate", frame="x=scan X, y=-scan Z, z=scan Y",
                body_position_m=(optical - mount).tolist(), optical_position_m=optical.tolist(),
                body_height_above_floor_m=height - mount[2], heading_deg=degrees_delta(yaw, 0),
                pitch_deg=pitch, vanishing_line_counts=[f[3] for f in fits],
                frame_costs=[f[0] for f in fits])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("preview", type=Path)
    parser.add_argument("model", type=Path)
    parser.add_argument("frames", type=Path, nargs="+", help="distinct actual 1280x720 Go2 captures")
    parser.add_argument("--camera-height", type=float, required=True, help="estimated optical height above floor in metres")
    parser.add_argument("--lens", type=float, nargs=9, metavar="N", help="fx fy cx cy k1 k2 p1 p2 k3")
    args = parser.parse_args()
    if not .12 <= args.camera_height <= 1 or not 2 <= len(args.frames) <= 12:
        parser.error("supply 2–12 stationary front frames and an optical height between 0.12 and 1 metres")
    if len(set(hashlib.sha256(p.read_bytes()).digest() for p in args.frames)) < 2:
        parser.error("supply independent captures")
    frames = [cv2.imread(str(path)) for path in args.frames]
    if any(im is None or im.shape[:2] != (720, 1280) for im in frames):
        parser.error("Go2 front frames must each be 1280x720")
    lens = args.lens or PRESET
    if not all(map(math.isfinite, lens)) or min(lens[:2]) <= 0:
        parser.error("invalid camera lens")
    cv2.setNumThreads(1)
    scan = Scan(args.preview, args.model, args.camera_height)
    with tempfile.TemporaryDirectory() as work:
        result = solve(scan, frames, lens, args.camera_height, load_renderer(work))
    print(json.dumps(dict(result, lens_source="supplied" if args.lens else "Go2 720p preset")))


if __name__ == "__main__":
    main()
