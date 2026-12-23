"""Match G1 live odometry-frame LiDAR to the BI site with Go2's wall matcher."""

import argparse
import base64
from collections import deque
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import hashlib
import io
import json
import math
import os
from pathlib import Path
import struct
import threading
import time
from urllib.request import ProxyHandler, Request, build_opener

from google.protobuf.descriptor_pb2 import FileDescriptorSet
from google.protobuf.message_factory import GetMessages
import numpy as np
from PIL import Image, ImageDraw
from websockets.sync.client import connect

from g1_route import (LIDAR_CLEARANCE_M, LiveGrid, MAX_WALK_M, MIN_WALK_M, available_points, avoid_crossing_mask,
                      clear_exit_segment, clear_robot_checked_step, clear_site_segment, destination_spans, floor_plan_path,
                      grid_spans, mapped_points, next_step_candidates, obstacle_distance, occupied_site_floor,
                      preview_path, route_mask, start_clearance)
from go2_localization import Go2Localization, allows_anchor, rotation, to_site
from navigation import NavigationRefused, _inflate
from site_route import ORIGIN, RES, SiteRouter, cell_of

SCHEMA = "wendy.g1-site-pose.v1"
MAX_AGE = 1.6
CELL_M = .08
MAX_GRID_AGE = 2.25
ANCHORED_LIMITS = (200, .15, .04)
ONBOARD_PACKET_LIMIT_S = .35  # Published by the NX-2 controller's BI navigation contract.
MOVABLE_FURNITURE = {"Table", "Chair", "Sofa", "Storage"}
TABLE_EXTRA_M = .15
DOOR_LINE_UP_M = 1.2         # where a doorway step starts, in front of the door's middle
DOOR_THROUGH_M = 1.0         # and where it ends, beyond it
DOOR_LINE_UP_REACH_M = .45   # she must stand this close to the line-up point to start one
ROOMY_EXTRA_M = .09
REVERIFY_WINDOW_S = 30.
def state_dir(file=__file__, env=None):
    """Where the recorded room map is kept: G1_SITE_STATE_DIR, else the checkout's
    .runtime, else /config (the app's persist volume) when this file is not inside a checkout
    (a container has it at /app)."""
    configured = (os.environ if env is None else env).get("G1_SITE_STATE_DIR")
    if configured:
        return Path(configured)
    parents = Path(file).resolve().parents
    return parents[2] / ".runtime" if len(parents) > 2 else Path("/config")


ROOM_MAP_FILE = state_dir() / "g1-room-map.npz"
ROOM_MAP_EVERY_S = 2.
ROOM_MAP_SAVE_S = 30.
ROOM_MAP_MIN_FIT = .35          # walking needs .15
ROOM_MAP_MIN_NOW = .40          # the walls she sees this moment, scored against the placement
ROOM_MAP_MAX_ANCHOR_M = .15     # walking allows .5
ROOM_MAP_MAX_ANCHOR_DEG = 8.    # walking allows about 28
ROOM_MAP_STILL_S = 4.           # she must have stood still this long
ROOM_MAP_TRUST_FRAMES = 300     # strong recordings before the map is used for placement
ROOM_MAP_WALL_MIN = 20
ROOM_MAP_WALL_SHARE = .25       # a wall cell must be in this share of the recordings
REVERIFY_DISTANCE_M = .18
REVERIFY_HEADING_RAD = math.radians(9)
CAMERA_TIEBREAK_MIN_FIT = .28       # allows cluttered near-table/TV fits (~0.30) when visually confirmed
CAMERA_TIEBREAK_BAND = .15          # consider rival lidar fits within this much of the best fit
CAMERA_TIEBREAK_RIVAL_BAND = .12    # any candidate within this much of the winner counts as a rival
CAMERA_TIEBREAK_MIN_SEP_M = .85     # refuse if a rival sits at nearly the same XY (e.g. flipped yaw)
CAMERA_TIEBREAK_MAX_CANDIDATES = 6
CAMERA_TIEBREAK_COOLDOWN_S = 15.
CAMERA_TIEBREAK_STILL_S = 2.
# A stale anchor: she was moved without her odometry following (carried, pushed on a stand, a slipped
# foot), so the walls she sees no longer match anywhere within the anchor's window. Only released when she
# is idle, has stood still this long, and sees enough wall (engine "unsure"/"locating", not "starting":
# a person blocking her view never releases it), continuously for ANCHOR_RELEASE_AFTER_S.
ANCHOR_RELEASE_STILL_S = 4.
ANCHOR_RELEASE_AFTER_S = 8.
# Auto-calibrate waits this long for a whole-scan search after dropping a stale anchor.
AUTO_CALIBRATE_SEARCH_WAIT_S = 12.
# A search over the whole scan (no anchor) uses only her latest scans. While she stands still the buffer
# (up to 90 scans, ~25 s) fills with people walking past and other clutter, which drags the wall match down:
# live on 4 Dec at the same spot, 8 scans 0.40, 15 scans 0.36, 30 scans 0.33-0.35, 90 scans 0.30, once 0.26,
# below the camera check's 0.28. 15 (~4 s) kept the right place first every time; 8 was once 0.19 m off.
PLACEMENT_SEARCH_SCANS = 15
# LiDAR alone may anchor her (Oliver, 4 Dec: "she can walk without the camera calibration") when the
# whole-scan match is as strong and as clear as the backend's own LiDAR-only walk gate (G1_MIN_WALL_FIT
# 0.35, G1_MIN_WALL_FIT_LEAD 0.08), she is idle and has stood still for the search window, and two
# searches in a row put her in the same place. 3 Dec's wrong spot (0.561 vs 0.518, lead 0.043) fails it.
LIDAR_ANCHOR_MIN_FIT = .35
LIDAR_ANCHOR_MIN_LEAD = .08
LIDAR_ANCHOR_STILL_S = 4.
LIDAR_ANCHOR_AGREE_M = .15
LIDAR_ANCHOR_AGREE_RAD = math.radians(9)
LIDAR_ANCHOR_CONFIRM_S = 2.
# A clear match is enough too (Oliver, 4 Dec): facing sofas and tables, which the scan does not count as wall,
# the right place scored 0.23-0.30 at about twice any other place. Same rule as the backend's walk gate
# (G1_MIN_CLEAR_WALL_FIT, G1_MIN_CLEAR_WALL_FIT_RATIO); the lead is still needed.
# Anchored and standing still, her wall match is re-scored this often on her latest scans, so the walk gate
# never judges her by a search made somewhere she has since walked (or been walked) away from.
FIT_REFRESH_S = 5.
LIDAR_ANCHOR_CLEAR_MIN_FIT = .22
CAMERA_WALK_MIN_FIT = .25           # backend G1_MIN_CAMERA_WALL_FIT: a camera-confirmed placement walks from here
LIDAR_ANCHOR_CLEAR_RATIO = 2.


def lidar_fit_verdict(best, second):
    """None when the match is strong (0.35 / 0.08) or clear (0.22, twice the runner-up, 0.08 ahead);
    otherwise why not: "wall_fit_weak" or "lidar_ambiguous"."""
    if best - second < LIDAR_ANCHOR_MIN_LEAD:
        return "lidar_ambiguous" if best >= LIDAR_ANCHOR_CLEAR_MIN_FIT else "wall_fit_weak"
    if best >= LIDAR_ANCHOR_MIN_FIT or (best >= LIDAR_ANCHOR_CLEAR_MIN_FIT and best >= LIDAR_ANCHOR_CLEAR_RATIO * max(0., second)):
        return None
    return "wall_fit_weak" if best < LIDAR_ANCHOR_CLEAR_MIN_FIT else "lidar_ambiguous"


def passes_lidar_anchor(fit):
    """(transform, best, runner_up) strong or clear enough for the LiDAR alone to anchor her."""
    return bool(fit) and lidar_fit_verdict(fit[1], fit[2]) is None


def site_place(pose, transform):
    """Where a (x, y, yaw) odometry pose sits on the site under a transform: {"xy": [x, y], "yaw": rad}."""
    xy = to_site([pose[:2]], transform)[0].tolist()
    yaw = pose[2] + transform["yaw_rad"]
    return {"xy": xy, "yaw": math.atan2(math.sin(yaw), math.cos(yaw))}


def other_place_best(ranked, pose, winner):
    """The best fit among `ranked` that is a different place from `winner` (> 0.5 m or > 0.5 rad away):
    the runner-up a placement is judged against, so the same spot nudged a little never counts as a rival."""
    for quality, transform in ranked:
        place = site_place(pose, transform)
        if (math.dist(place["xy"], winner["xy"]) > .5
                or abs(math.remainder(place["yaw"] - winner["yaw"], 2 * math.pi)) > .5):
            return float(quality)
    return 0.


def same_place(a, b):
    return bool(a and b) and math.dist(a["xy"], b["xy"]) <= LIDAR_ANCHOR_AGREE_M and \
        abs(math.remainder(a["yaw"] - b["yaw"], 2 * math.pi)) <= LIDAR_ANCHOR_AGREE_RAD
CAMERA_TIEBREAK_FRAME_MAX_AGE_S = 25.
CAMERA_TIEBREAK_G1_HEIGHT_M = 1.32  # Unitree G1 standing height
CAMERA_TIEBREAK_G1_RADIUS_M = .30   # half-width for 3D projection box


def check(label, value, limit, unit="", *, minimum=False):
    return {"label": label, "value": value, "limit": limit, "unit": unit,
            "operator": ">=" if minimum else "<="}


class G1Refusal(ValueError):
    def __init__(self, reason, checks):
        super().__init__(reason)
        self.checks = checks


@dataclass(frozen=True)
class VerifiedWallView:
    epoch: str
    at: float
    site_xy: np.ndarray
    heading: float
    wall_cells: frozenset

    def agrees(self, other):
        if (self.epoch == other.epoch or not 0 < other.at - self.at <= REVERIFY_WINDOW_S
                or math.dist(self.site_xy, other.site_xy) > REVERIFY_DISTANCE_M
                or abs(math.remainder(self.heading - other.heading, 2 * math.pi)) > REVERIFY_HEADING_RAD):
            return False

        def coverage(new, reference):
            return sum(any((x + dx, y + dy) in reference for dx in (-1, 0, 1) for dy in (-1, 0, 1))
                       for x, y in new) / len(new)

        return min(coverage(self.wall_cells, other.wall_cells), coverage(other.wall_cells, self.wall_cells)) >= .8


def structural_cells(scans):
    points = np.concatenate(scans)
    cells = np.floor(points[:, :2] / CELL_M).astype(np.int32)
    xy, membership = np.unique(cells, axis=0, return_inverse=True)
    bottom = np.full(len(xy), np.inf)
    top = np.full(len(xy), -np.inf)
    np.minimum.at(bottom, membership, points[:, 2])
    np.maximum.at(top, membership, points[:, 2])
    centers = (xy + .5) * CELL_M
    tall = (top > .45) & (top - bottom > .5)
    low = ~tall & (top > .12)
    return centers[tall], centers[low]


def project_g1_box(pose, site_xy):
    """Project a standing G1 volume at site_xy into a calibrated camera; None if occluded or out of view."""
    if hasattr(pose, "behind_wall") and pose.behind_wall(site_xy):
        return None
    dist = math.hypot(site_xy[0] - pose.centre[0], site_xy[1] + pose.centre[2])
    if not (.4 <= dist <= pose.max_range):
        return None
    mid = pose.project(site_xy, CAMERA_TIEBREAK_G1_HEIGHT_M * .5)
    if mid is None:
        return None
    w, h = pose.size
    if not (0 <= mid[0] <= w and 0 <= mid[1] <= h):
        return None
    r = CAMERA_TIEBREAK_G1_RADIUS_M
    pixels = [mid]
    for dx in (-r, r):
        for dy in (-r, r):
            for z in (0., CAMERA_TIEBREAK_G1_HEIGHT_M):
                p = pose.project([site_xy[0] + dx, site_xy[1] + dy], z)
                if p is not None:
                    pixels.append(p)
    us = [min(w, max(0., p[0])) for p in pixels]
    vs = [min(h, max(0., p[1])) for p in pixels]
    x0 = max(0, int(min(us) / w * 1000) - 25)
    y0 = max(0, int(min(vs) / h * 1000) - 25)
    x1 = min(1000, int(max(us) / w * 1000) + 25)
    y1 = min(1000, int(max(vs) / h * 1000) + 25)
    if x1 - x0 < 25 or y1 - y0 < 40:
        return None
    return {"bbox_1000": [x0, y0, x1, y1], "distance_m": round(dist, 2)}


def inspect_g1_candidate(camera, bbox_1000, *, vlm_url=None, model=None, timeout_s=10, opener=None):
    """Ask the local VLM whether a bipedal humanoid robot (Unitree G1) stands inside bbox_1000."""
    from site_find import resolve_vlm_model
    raw_data_url = camera["raw_data_url"]
    image = Image.open(io.BytesIO(base64.b64decode(raw_data_url.split(",", 1)[1]))).convert("RGB")
    w, h = image.size
    x0, y0, x1, y1 = [int(v) for v in bbox_1000]
    rect = (x0 * w / 1000, y0 * h / 1000, x1 * w / 1000, y1 * h / 1000)

    marked = image.copy()
    ImageDraw.Draw(marked).rectangle(rect, outline=(0, 255, 255), width=3)

    bw, bh = rect[2] - rect[0], rect[3] - rect[1]
    pad_x, pad_y = max(bw * .45, 60.), max(bh * .35, 60.)
    win = (int(max(0, rect[0] - pad_x)), int(max(0, rect[1] - pad_y)),
           int(min(w, rect[2] + pad_x)), int(min(h, rect[3] + pad_y)))
    crop = image.crop(win)
    local_rect = (rect[0] - win[0], rect[1] - win[1], rect[2] - win[0], rect[3] - win[1])
    ImageDraw.Draw(crop).rectangle(local_rect, outline=(0, 255, 255), width=3)
    scale = min(4., 448 / max(crop.size))
    if scale > 1:
        crop = crop.resize((round(crop.width * scale), round(crop.height * scale)), Image.LANCZOS)

    def encode_jpeg(pic):
        buf = io.BytesIO()
        pic.save(buf, format="JPEG", quality=88)
        return "data:image/jpeg;base64," + base64.b64encode(buf.getvalue()).decode()

    base_url = (vlm_url or os.environ.get("ROOM_VLM_URL", "http://127.0.0.1:18091")).rstrip("/")
    chosen_model = resolve_vlm_model(base_url, model or os.environ.get("ROOM_VLM_MODEL") or None)
    schema = {
        "type": "object",
        "additionalProperties": False,
        "required": ["what_is_inside_box", "humanoid_robot_inside_box", "robot_posture", "confidence"],
        "properties": {
            "what_is_inside_box": {"type": "string"},
            "humanoid_robot_inside_box": {"type": "boolean"},
            "robot_posture": {"type": "string", "enum": ["standing", "lying_or_sitting", "no_robot"]},
            "confidence": {"type": "string", "enum": ["high", "medium", "low"]},
        },
    }
    prompt = (
        "Image 1 is a fixed room camera view with a bright cyan rectangle marking one candidate floor spot "
        "(about 1.3 m tall). Image 2 is an enlarged close-up of that same area with the exact same cyan rectangle.\n"
        "First write what_is_inside_box: describe plainly what is physically standing inside the cyan rectangle "
        '(for example "empty floor and table edge", "a human person standing", "grey and black bipedal humanoid robot", '
        '"office chair").\n'
        "Then set humanoid_robot_inside_box=true ONLY if a bipedal humanoid robot (a grey/black/white Unitree G1 "
        "humanoid robot — NOT a human person, NOT a four-legged robot dog, NOT a chair, stand, tripod, or mannequin) "
        "is standing directly INSIDE the cyan rectangle (its body/torso mostly within the rectangle, not merely nearby outside it).\n"
        'Set robot_posture: "standing" when that robot is upright on its feet, "lying_or_sitting" when it is lying '
        'down, sitting, slumped or folded, and "no_robot" when there is no humanoid robot in the rectangle.\n'
        'Set confidence to "high" only when the humanoid robot is clearly recognizable inside the cyan rectangle '
        '(or clearly absent when false); otherwise "medium" or "low".'
    )
    payload = json.dumps({
        "model": chosen_model,
        "reasoning_effort": "none",
        "temperature": 0,
        "max_tokens": 160,
        "response_format": {"type": "json_schema", "json_schema": {"name": "g1_candidate_check", "strict": True, "schema": schema}},
        "messages": [{"role": "user", "content": [
            {"type": "text", "text": prompt},
            {"type": "image_url", "image_url": {"url": encode_jpeg(marked)}},
            {"type": "image_url", "image_url": {"url": encode_jpeg(crop)}},
        ]}],
    }).encode()
    http = opener or build_opener(ProxyHandler({}))
    t0 = time.monotonic()
    with http.open(Request(base_url + "/v1/chat/completions", data=payload,
                           headers={"Content-Type": "application/json"}), timeout=timeout_s) as resp:
        reply = json.loads(resp.read(200_000))
    parsed = json.loads((reply.get("choices") or [{}])[0].get("message", {}).get("content") or "")
    if (not isinstance(parsed.get("humanoid_robot_inside_box"), bool) or parsed.get("confidence") not in ("high", "medium", "low")
            or parsed.get("robot_posture") not in ("standing", "lying_or_sitting", "no_robot")):
        raise ValueError("Invalid G1 camera check response")
    # The live G1 is on its feet whenever it is placed (idle, odometry running). A robot lying or sitting is
    # another one, powered down (4 Dec: a second G1 lying on its back in Room 1 made every placement
    # "ambiguous_camera"), so only a standing robot counts.
    return {
        "present": parsed["humanoid_robot_inside_box"] and parsed["robot_posture"] == "standing",
        "posture": parsed["robot_posture"],
        "confidence": parsed["confidence"],
        "what_is_there": str(parsed.get("what_is_inside_box") or "")[:160],
        "model": chosen_model,
        "latency_s": round(time.monotonic() - t0, 2),
    }


def select_camera_tiebreak(candidates, odom_xy, odom_yaw, cameras, *, inspector=inspect_g1_candidate,
                           min_fit=CAMERA_TIEBREAK_MIN_FIT, band=CAMERA_TIEBREAK_BAND,
                           rival_band=CAMERA_TIEBREAK_RIVAL_BAND, min_sep_m=CAMERA_TIEBREAK_MIN_SEP_M,
                           max_candidates=CAMERA_TIEBREAK_MAX_CANDIDATES):
    """Choose among competing LiDAR fits using calibrated room cameras.

    Refuses unless exactly one candidate (with quality >= min_fit) is confirmed with high confidence,
    no other candidate looks positive, no rival sits at the same XY (heading tie), and every strictly
    higher-scoring LiDAR candidate was actually seen and ruled out by a camera.
    """
    if not candidates:
        return {"status": "no_candidates", "winner": None, "checked": []}
    if not cameras:
        return {"status": "no_cameras", "winner": None, "checked": []}
    ordered = sorted(((float(q), tf) for q, tf in candidates), key=lambda row: row[0], reverse=True)
    best_quality = ordered[0][0]
    if best_quality < min_fit:
        return {"status": "wall_fit_weak", "winner": None, "checked": []}

    floor_cut = max(.22, best_quality - band)
    pool = []
    for quality, tf in ordered:
        if quality < floor_cut or len(pool) >= max_candidates:
            break
        site_xy = to_site([odom_xy], tf)[0].tolist()
        yaw = odom_yaw + tf["yaw_rad"]
        site_yaw = math.atan2(math.sin(yaw), math.cos(yaw))
        best_view = None
        for cam in cameras:
            proj = project_g1_box(cam["pose"], site_xy)
            if proj is not None and (best_view is None or proj["distance_m"] < best_view[1]["distance_m"]):
                best_view = (cam, proj)
        pool.append({
            "quality": quality,
            "transform": tf,
            "site_xy": site_xy,
            "site_yaw": site_yaw,
            "camera": best_view[0] if best_view else None,
            "projection": best_view[1] if best_view else None,
            "verdict": None,
        })

    visible = [item for item in pool if item["camera"] is not None]
    if not any(item["quality"] >= min_fit for item in visible):
        return {"status": "no_camera_coverage", "winner": None, "checked": []}

    def run_one(item):
        try:
            return inspector(item["camera"], item["projection"]["bbox_1000"])
        except Exception:
            return None

    if len(visible) > 1:
        with ThreadPoolExecutor(max_workers=2) as pool_exec:
            verdicts = list(pool_exec.map(run_one, visible))
    else:
        verdicts = [run_one(visible[0])]
    for item, verdict in zip(visible, verdicts):
        item["verdict"] = verdict

    summary = []
    for item in pool:
        cam = item["camera"]
        v = item["verdict"]
        summary.append({
            "quality": round(item["quality"], 3),
            "site_xy": [round(item["site_xy"][0], 2), round(item["site_xy"][1], 2)],
            "camera_id": cam["camera_id"] if cam else None,
            "camera_name": cam.get("camera_name") if cam else None,
            "present": v.get("present") if isinstance(v, dict) else None,
            "confidence": v.get("confidence") if isinstance(v, dict) else None,
            "what_is_there": v.get("what_is_there") if isinstance(v, dict) else None,
        })

    positives = [item for item in visible if isinstance(item["verdict"], dict) and item["verdict"].get("present") is True]
    confirmed = [item for item in positives if item["verdict"].get("confidence") == "high"]
    if not positives:
        return {"status": "robot_not_seen", "winner": None, "checked": summary}
    if len(positives) > 1:
        return {"status": "ambiguous_camera", "winner": None, "checked": summary}
    if len(confirmed) != 1:
        return {"status": "low_confidence", "winner": None, "checked": summary}
    winner = confirmed[0]
    if winner["quality"] < min_fit:
        return {"status": "winner_below_min_fit", "winner": None, "checked": summary}

    # Refuse if any competitive rival sits at nearly the same XY (camera position cannot break a heading tie).
    for quality, tf in ordered:
        if tf is winner["transform"] or quality < winner["quality"] - rival_band:
            continue
        other_xy = to_site([odom_xy], tf)[0]
        if math.dist(other_xy, winner["site_xy"]) < min_sep_m:
            return {"status": "heading_ambiguous", "winner": None, "checked": summary}

    # Never overrule a tied or higher-scoring LiDAR fit unless a camera actually inspected and ruled it out.
    for item in pool:
        if item is winner or item["quality"] < winner["quality"] - 1e-6:
            continue
        v = item["verdict"]
        ruled_out = isinstance(v, dict) and v.get("present") is False and v.get("confidence") in ("high", "medium")
        if not ruled_out:
            return {"status": "higher_candidate_unverified", "winner": None, "checked": summary}

    return {
        "status": "confirmed",
        "winner": {
            "quality": winner["quality"],
            "transform": winner["transform"],
            "site_xy": winner["site_xy"],
            "site_yaw": winner["site_yaw"],
            "camera_id": winner["camera"]["camera_id"],
            "camera_name": winner["camera"].get("camera_name"),
            "bbox_1000": winner["projection"]["bbox_1000"],
            "what_is_there": winner["verdict"].get("what_is_there"),
        },
        "checked": summary,
    }


def pose_mode(state):
    """The mapper's mode ("idle", "going", ...) from a (pose, frames, mode) state, or None."""
    return state[2] if state else None


class G1SiteLocalization:
    def __init__(self, preview, url, doors_path=None, anchor=None, auto_reverify=False, route_preferences=None,
                 camera_tiebreak=None):
        self.url = url
        self.anchor = anchor
        self.auto_reverify = auto_reverify
        self.camera_tiebreak_fn = camera_tiebreak
        self.camera_tiebreak_at = 0.
        self.last_camera_tiebreak = None
        self.anchor_weak_since = None
        self.last_anchor_release = None
        self.lidar_anchor_vote = None
        self.fit_refreshed_at = 0.
        self.verified_view = None
        self.still_pose = None
        self.floor_at = self.still_at = 0.
        self.lock = threading.Lock()
        self.samples = deque(maxlen=90)
        self.trajectory = deque(maxlen=150)
        self.engine = Go2Localization(preview, self.source, doors_path=doors_path, anchored_limits=ANCHORED_LIMITS)
        router = SiteRouter(preview)
        fixed = SiteRouter({**preview, "meshes": [mesh for mesh in preview["meshes"]
                                                  if mesh["category"] not in MOVABLE_FURNITURE]})
        self.room_floor = router.floor & ~router.static
        self.fixed_floor = fixed.floor & ~fixed.static
        # Tables count as fixed and a little larger than scanned: the head LiDAR barely
        # sees a table edge, and an arm reached one (Oliver, 2026-12-02).
        tables = SiteRouter({**preview, "meshes": [mesh for mesh in preview["meshes"]
                                                   if mesh["category"] in ("Floor", "Table")]})
        tables = _inflate(tables.static, TABLE_EXTRA_M, RES)
        self.room_floor &= ~tables
        self.fixed_floor &= ~tables
        # Doors are closed to the G1 unless the route preferences name them (Oliver opens
        # each one after supervising the first walk through it).
        open_doors = tuple((route_preferences or {}).get("g1_open_doors", ()))
        self.open_doors = open_doors
        for name, mask in router.door_masks.items():
            if any(name.rsplit("/", 1)[-1] == door for door in open_doors):
                continue
            self.room_floor &= ~mask
            self.fixed_floor &= ~mask
        if route_preferences is not None:
            self.check_site(route_preferences)
            excluded = avoid_crossing_mask(self.room_floor.shape, route_preferences["avoid_crossings"])
            self.room_floor &= ~excluded
            self.fixed_floor &= ~excluded
        mapped_exclusions = fixed.floor & ~self.fixed_floor
        self.mapped_obstacles = (np.argwhere(mapped_exclusions) + .5) * RES + ORIGIN
        self.floor_colors = {
            "green_rows": grid_spans(self.fixed_floor),
            "red_rows": grid_spans(mapped_exclusions),
            "cell_m": RES,
        }
        self.safe_floor = route_mask(self.room_floor)
        self.fixed_safe_floor = route_mask(self.fixed_floor)
        self.floor_plan_preview = route_mask(self.fixed_floor, LIDAR_CLEARANCE_M)
        # Tried first: the same drawing with ROOMY_EXTRA_M more room, so a path does not
        # hug a column or wall where the passage is wide enough to stay off it.
        self.floor_plan_roomy = route_mask(self.fixed_floor, LIDAR_CLEARANCE_M + ROOMY_EXTRA_M)
        self.live_grid = None
        self.recording = False  # Only the running service records; tests and tools never write the map.
        self.room_map_at = self.room_map_saved_at = 0.
        self.room_map = {name: np.zeros(self.fixed_floor.shape, dtype=np.uint16) for name in ("free", "occupied", "tall")}
        self.room_map_frames = 0
        self.room_map_walls = 0
        self.room_map_score = None
        try:
            with np.load(ROOM_MAP_FILE) as saved:
                if json.loads(str(saved["site"])) == self.engine.identity and saved["free"].shape == self.fixed_floor.shape:
                    self.room_map = {name: saved[name].copy() for name in self.room_map}
                    self.room_map_frames = int(saved["frames"])
        except (OSError, ValueError, KeyError):
            pass
        # Once the G1 has seen the room often enough, match it against the walls it has
        # itself seen again and again as well as the scan's. A tighter match, and each
        # strong run then sharpens the map further.
        if self.room_map_frames >= ROOM_MAP_TRUST_FRAMES:
            seen = self.room_map["tall"] >= max(ROOM_MAP_WALL_MIN, ROOM_MAP_WALL_SHARE * self.room_map_frames)
            self.room_map_walls = self.engine.field.reinforce((np.argwhere(seen) + .5) * RES + ORIGIN)
        self.state = None
        self.packet_age = None
        self.state_at = self.scan_at = self.frames_at = 0.
        self.observed_at_ms = None
        self.epoch = 0
        self.odom_epoch = None
        self.aligned_epoch = None

    def reset(self, packet_age=None):
        with self.lock:
            self.samples.clear()
            self.trajectory.clear()
            self.state = None
            self.packet_age = packet_age
            self.state_at = self.scan_at = self.frames_at = 0.
            self.observed_at_ms = None
            self.epoch += 1
            self.odom_epoch = None
            self.live_grid = None
            self.still_pose = None
            self.floor_at = self.still_at = 0.
            self.camera_tiebreak_at = 0.

    def add_state(self, state):
        # x/y/yaw are the live odometry pose. map_x/map_y/map_yaw and map are never read.
        pose = (state.get("x"), state.get("y"), state.get("yaw"))
        age = state.get("lidar_age_s")
        if state.get("odometry_lost") or state.get("lidar_error") or state.get("calibrated") is not True \
                or not all(type(value) in (int, float) and math.isfinite(value) for value in (*pose, age)) \
                or not 0 <= age <= .5:
            self.reset(age if type(age) in (int, float) and math.isfinite(age) and age >= 0 else None)
            return
        frames = state.get("frames")
        if type(frames) is not int or frames < 10:
            self.reset(age)
            return
        with self.lock:
            epoch = state.get("odom_epoch")
            if self.state and (frames < self.state[1] or epoch != self.odom_epoch):
                self.samples.clear()
                self.trajectory.clear()
                self.observed_at_ms = None
                self.epoch += 1
                self.live_grid = None
                self.still_pose = None
                self.floor_at = self.still_at = 0.
                self.camera_tiebreak_at = 0.
            now = time.monotonic()
            self.packet_age = age
            if state.get("floor_fit"):
                self.floor_at = now
            still = self.still_pose
            robot = state.get("robot") or {}
            if (still is None or state.get("mode") != "idle" or not robot.get("controller_neutral")
                    or not robot.get("upright") or math.dist(still[:2], pose[:2]) > .04
                    or abs(math.remainder(still[2] - pose[2], 2 * math.pi)) > math.radians(3)):
                self.still_pose = pose
                self.still_at = now
            if self.state is None or frames != self.state[1]:
                self.frames_at = now
                # Receipt of a new mapper frame, independent of status reads.
                self.observed_at_ms = time.time_ns() // 1_000_000
            if not self.trajectory or np.linalg.norm(np.subtract(pose[:2], self.trajectory[-1])) >= .10:
                self.trajectory.append(pose[:2])
            self.odom_epoch = epoch
            self.state = (pose, frames, state.get("mode"))
            self.state_at = now

    def add_scan(self, message):
        if message.frame_id != "odom" or message.point_stride != 16 or len(message.data) % 16:
            return
        fields = [(field.name, field.offset, field.type) for field in message.fields]
        if fields != [("x", 0, 7), ("y", 4, 7), ("z", 8, 7), ("height", 12, 7)]:
            return
        points = np.frombuffer(message.data, dtype="<f4").reshape(-1, 4)[:, [0, 1, 3]]
        points = points[np.isfinite(points).all(axis=1) & (abs(points[:, :2]) < 50).all(axis=1)
                        & (points[:, 2] > -.25) & (points[:, 2] < 2.6)]
        if not len(points):
            return
        now = time.monotonic()
        with self.lock:
            if now - self.scan_at >= .25:
                self.samples.append(points)
                self.scan_at = now

    def source(self):
        with self.lock:
            if not self.is_fresh():
                raise ValueError("G1 odometry unavailable")
            pose, frames, _ = self.state
            scans, trajectory = list(self.samples), list(self.trajectory)
            anchor = self.anchor if self.anchor and self.anchor["odom_epoch"] == self.odom_epoch else None
        # Standing still, older scans are the same view plus whoever walked past: score the latest ones.
        # Walking, every scan adds new wall along the way, so all of them are kept.
        if anchor is None or pose_mode(self.state) == "idle":
            scans = scans[-PLACEMENT_SEARCH_SCANS:]
        tall, low = structural_cells(scans)
        # Normalize the sensor data to the same input contract as Go2.
        return {"schema": "wendy.go2-map-points.v1", "tall": tall, "low": low,
                "pose": [*pose[:2], 0., pose[2]], "trajectory": trajectory,
                "scans_published": frames, "site_anchor": anchor}

    def is_fresh(self):
        return self.state and self.samples and time.monotonic() - min(self.state_at, self.scan_at, self.frames_at) <= MAX_AGE

    def align(self, stopping):
        last_epoch = None
        while not stopping.is_set():
            with self.lock:
                epoch = self.epoch
            if epoch != last_epoch:
                with self.engine.lock:
                    self.engine.transform = self.engine.source = self.engine.confidence = None
                    self.engine.last_fit = None
                    self.engine.last_candidates = None
                    self.engine.state = "waiting"
                last_epoch = epoch
            if self.engine.read():
                self.engine.align()
                with self.lock, self.engine.lock:
                    if self.epoch == epoch and self.is_fresh():
                        self.aligned_epoch = epoch
                        if self.auto_reverify:
                            self.reverify()
                if self.release_stale_anchor(epoch):
                    continue
                if self.try_lidar_anchor(epoch):
                    continue
                self.refresh_fit(epoch)
                if getattr(self, "camera_tiebreak_fn", None) is not None and self.try_camera_tiebreak(epoch):
                    continue
            stopping.wait(2)

    def try_camera_tiebreak(self, epoch, force=False):
        """When unanchored and idle, ask room cameras to pick the true G1 among competing LiDAR fits.

        `force` (Auto-calibrate) skips the cooldown; every other check is the same.
        """
        tiebreak_fn = getattr(self, "camera_tiebreak_fn", None)
        if tiebreak_fn is None:
            return False
        now = time.monotonic()
        with self.lock, self.engine.lock:
            if (self.epoch != epoch or not self.is_fresh() or self.state is None or not self.odom_epoch
                    or self.state[2] != "idle"):
                return False
            if self.anchor and self.anchor["odom_epoch"] == self.odom_epoch:
                return False
            if now - self.still_at < CAMERA_TIEBREAK_STILL_S:
                return False
            if not force and now - getattr(self, "camera_tiebreak_at", 0.) < CAMERA_TIEBREAK_COOLDOWN_S:
                return False
            candidates = list(getattr(self.engine, "last_candidates", None) or ())
            if not candidates:
                return False
            pose = self.state[0]
            odom_epoch = self.odom_epoch
            self.camera_tiebreak_at = now
        try:
            outcome = tiebreak_fn(candidates, [pose[0], pose[1]], pose[2])
        except Exception as error:
            outcome = {"status": "error", "reason": type(error).__name__, "winner": None, "checked": []}
        record = {
            "status": outcome.get("status"),
            "checked": outcome.get("checked") or [],
            "odom_epoch": odom_epoch,
            "at": round(time.time(), 1),
        }
        if outcome.get("reason"):
            record["reason"] = outcome["reason"]
        winner = outcome.get("winner")
        if outcome.get("status") != "confirmed" or not winner:
            with self.lock:
                self.last_camera_tiebreak = record
            return False
        with self.lock:
            record["camera_id"] = winner.get("camera_id")
            record["camera_name"] = winner.get("camera_name")
            self.last_camera_tiebreak = record
            if (self.epoch != epoch or not self.is_fresh() or self.state is None
                    or self.odom_epoch != odom_epoch):
                return False
            if self.anchor and self.anchor["odom_epoch"] == odom_epoch:
                return False
            cur_pose, _, cur_mode = self.state
            if (cur_mode != "idle" or math.dist(cur_pose[:2], pose[:2]) > .05
                    or abs(math.remainder(cur_pose[2] - pose[2], 2 * math.pi)) > math.radians(3)):
                return False
            self.anchor = {
                "odom_epoch": odom_epoch,
                "odom_xy": [cur_pose[0], cur_pose[1]],
                "odom_yaw": cur_pose[2],
                "site_xy": list(winner["site_xy"]),
                "site_yaw": float(winner["site_yaw"]),
                "margin_m": .50,
                "yaw_margin": .50,
                "source": "camera_tiebreak",
                "camera_id": winner.get("camera_id"),
                "camera_name": winner.get("camera_name"),
            }
            self.verified_view = None
            self.epoch += 1
        print("G1 map alignment anchored via room camera tie-break", odom_epoch,
              winner.get("camera_name") or winner.get("camera_id"), flush=True)
        return True

    def reverify(self):
        """Check continuity in RAM across a short restart, while the robot is idle."""
        engine = self.engine
        fit = engine.transform
        if engine.state != "placed" or not fit or not self.odom_epoch or self.state[2] != "idle":
            return
        now = time.monotonic()
        pose = self.state[0]
        source_pose = engine.source["pose"]
        if (now - self.still_at < 2. or now - self.floor_at > MAX_AGE
                or math.dist(source_pose[:2], pose[:2]) > .04
                or abs(math.remainder(source_pose[3] - pose[2], 2 * math.pi)) > math.radians(3)
                or engine.field.quality(engine.source, fit) < .26):
            return
        site_xy = to_site([pose[:2]], fit)[0]
        tall = engine.source["tall"]
        body = (tall - pose[:2]) @ rotation(pose[2])
        distance = np.linalg.norm(body, axis=1)
        fixed_walls = engine.field.distances(to_site(tall, fit)) <= .12
        wall_cells = np.unique(np.floor(body[fixed_walls & (distance >= .75) & (distance <= 4.5)] / CELL_M), axis=0)
        sectors = np.floor((np.arctan2(wall_cells[:, 1], wall_cells[:, 0]) + math.pi) * (4 / math.pi)).astype(int) % 8
        if len(wall_cells) < 120 or np.count_nonzero(np.bincount(sectors) >= 15) < 3:
            return
        view = VerifiedWallView(self.odom_epoch, now, site_xy, pose[2] + fit["yaw_rad"],
                                frozenset(map(tuple, wall_cells)))
        if self.can_walk(fit):
            self.verified_view = view
            return
        previous = self.verified_view
        confidence = engine.confidence or {"best": 0., "runner_up": 0.}
        if (previous is None or confidence["best"] - confidence["runner_up"] < .10
                or not previous.agrees(view)):
            return
        self.anchor = {"odom_epoch": self.odom_epoch, "odom_xy": list(pose[:2]), "odom_yaw": pose[2],
                       "site_xy": previous.site_xy.tolist(), "site_yaw": previous.heading,
                       "margin_m": REVERIFY_DISTANCE_M, "yaw_margin": REVERIFY_HEADING_RAD}
        self.verified_view = view
        print("G1 map alignment reverified from live LiDAR", self.odom_epoch, flush=True)

    def can_walk(self, fit):
        anchor = self.anchor
        return bool(anchor and self.odom_epoch == anchor["odom_epoch"] and allows_anchor(fit, anchor))

    def placement_id(self, fit):
        return hashlib.sha256(json.dumps([self.odom_epoch, self.epoch, fit], sort_keys=True).encode()).hexdigest()

    def check_site(self, request):
        if any(request.get(key) != value for key, value in self.engine.identity.items()):
            raise ValueError("wrong_site")

    def read_goal(self, request):
        self.check_site(request)
        point = request.get("goal_xy_m")
        if not isinstance(point, list) or len(point) != 2 or any(
            type(v) not in (float, int) or not math.isfinite(v) for v in point
        ):
            raise ValueError("invalid_goal")
        return np.asarray(point)

    def recalibrate(self, request):
        position = self.read_goal(request)
        heading = request.get("heading_rad")
        if type(heading) not in (float, int) or not math.isfinite(heading) or not -math.pi <= heading <= math.pi:
            raise ValueError("invalid_heading")
        row, column = cell_of(position)
        if not (0 <= row < self.fixed_floor.shape[0] and 0 <= column < self.fixed_floor.shape[1]
                and self.fixed_floor[row, column]):
            raise ValueError("g1_anchor_off_floor")
        with self.lock:
            if (not self.is_fresh() or self.state[2] != "idle" or not self.odom_epoch
                    or time.monotonic() - self.still_at < 2):
                raise G1Refusal("g1_recalibration_requires_idle", self.alignment_checks())
            if request.get("odom_epoch") != self.odom_epoch:
                raise ValueError("alignment_changed")
            x, y, yaw = self.state[0]
            self.anchor = {"odom_epoch": self.odom_epoch, "odom_xy": [x, y], "odom_yaw": yaw,
                           "site_xy": position.tolist(), "site_yaw": heading, "margin_m": .50, "yaw_margin": .50}
            self.verified_view = None
            self.epoch += 1
        return {"accepted": True}

    def try_lidar_anchor(self, epoch, now=None, search=None):
        """Anchor from the LiDAR alone when the whole-scan match is strong, clear and repeatable (LIDAR_ANCHOR_*).

        The engine's placement must pass the thresholds; then, at least LIDAR_ANCHOR_CONFIRM_S later, a fresh
        whole-scan search on her newest scans must pass them too and put her in the same place. True when anchored.
        """
        now = time.monotonic() if now is None else now
        with self.lock, self.engine.lock:
            anchor = self.anchor
            if anchor and self.odom_epoch and anchor["odom_epoch"] == self.odom_epoch:
                self.lidar_anchor_vote = None
                return False
            fit = getattr(self.engine, "last_fit", None)
            if (self.epoch != epoch or not self.is_fresh() or self.state is None or self.state[2] != "idle"
                    or now - self.still_at < LIDAR_ANCHOR_STILL_S or getattr(self.engine, "state", None) != "placed"
                    or not passes_lidar_anchor(fit)):
                self.lidar_anchor_vote = None
                return False
            pose = self.state[0]
            first = site_place(pose, fit[0])
            vote = self.lidar_anchor_vote
            if not vote or vote["odom_epoch"] != self.odom_epoch or not same_place(vote["place"], first):
                self.lidar_anchor_vote = {"odom_epoch": self.odom_epoch, "place": first, "at": now}
                return False
            if now - vote["at"] < LIDAR_ANCHOR_CONFIRM_S:
                return False
            odom_epoch = self.odom_epoch
        # The confirming search runs outside the locks: it takes about a third of a second.
        try:
            ranked = (search or self.whole_scan_search)()
        except Exception:
            return False
        best, second = (ranked[0][0], ranked[1][0] if len(ranked) > 1 else 0.) if ranked else (0., 0.)
        with self.lock:
            if (self.epoch != epoch or self.odom_epoch != odom_epoch or self.state is None or self.state[2] != "idle"
                    or (self.anchor and self.anchor["odom_epoch"] == odom_epoch)):
                return False
            pose = self.state[0]
            again = site_place(pose, ranked[0][1]) if ranked else None
            if not ranked or not passes_lidar_anchor((ranked[0][1], best, second)) or not same_place(first, again):
                self.lidar_anchor_vote = None
                return False
            self.anchor = {
                "odom_epoch": odom_epoch, "odom_xy": [pose[0], pose[1]], "odom_yaw": pose[2],
                "site_xy": again["xy"], "site_yaw": again["yaw"], "margin_m": .50, "yaw_margin": .50,
                "source": "lidar", "fit": round(float(best), 3), "lead": round(float(best - second), 3),
            }
            self.lidar_anchor_vote = None
            self.fit_refreshed_at = 0.
            self.verified_view = None
            self.epoch += 1
        print("G1 map alignment anchored from the LiDAR alone", odom_epoch, again["xy"], round(best, 3),
              round(best - second, 3), flush=True)
        return True

    def anchored_since(self, epoch):
        """The anchor made for this odometry session after `epoch` began (by any path), or None."""
        with self.lock:
            anchor = self.anchor
            if anchor and self.odom_epoch and anchor["odom_epoch"] == self.odom_epoch and self.epoch > epoch:
                return dict(anchor)
        return None

    def confirm_lidar_now(self, epoch, wait=time.sleep, clock=time.monotonic):
        """Auto-calibrate's LiDAR step: the fresh search must pass LIDAR_ANCHOR_*, and so must a second one
        LIDAR_ANCHOR_CONFIRM_S later, in the same place. Anchors on success. Returns {"status": ...}:
        "lidar" (anchored), "wall_fit_weak", "lidar_ambiguous" (lead too small) or "lidar_disagrees".
        """
        with self.lock, self.engine.lock:
            fit = getattr(self.engine, "last_fit", None)
            count = len(self.engine.source["tall"]) if getattr(self.engine, "source", None) is not None else 0
            if not fit or self.state is None or self.epoch != epoch:
                return {"status": "no_candidates"}
            result = {"fit": round(float(fit[1]), 3), "lead": round(float(fit[1] - fit[2]), 3), "wall_cells": count}
            verdict = lidar_fit_verdict(fit[1], fit[2])
            if verdict:
                return {**result, "status": verdict}
            first = site_place(self.state[0], fit[0])
            odom_epoch = self.odom_epoch
        until = clock() + LIDAR_ANCHOR_CONFIRM_S
        while clock() < until:
            wait(.25)
        try:
            ranked = self.whole_scan_search()
        except Exception:
            return {**result, "status": "no_candidates"}
        if not ranked:
            return {**result, "status": "no_candidates"}
        best, second = ranked[0][0], (ranked[1][0] if len(ranked) > 1 else 0.)
        with self.lock:
            if self.epoch != epoch or self.odom_epoch != odom_epoch or self.state is None or self.state[2] != "idle":
                return {**result, "status": "lidar_disagrees"}
            pose = self.state[0]
            again = site_place(pose, ranked[0][1])
            result.update(fit=round(float(min(fit[1], best)), 3), lead=round(float(min(fit[1] - fit[2], best - second)), 3))
            verdict = lidar_fit_verdict(best, second)
            if verdict:
                return {**result, "status": verdict}
            if not same_place(first, again):
                return {**result, "status": "lidar_disagrees"}
            self.anchor = {
                "odom_epoch": odom_epoch, "odom_xy": [pose[0], pose[1]], "odom_yaw": pose[2],
                "site_xy": again["xy"], "site_yaw": again["yaw"], "margin_m": .50, "yaw_margin": .50,
                "source": "lidar", "fit": result["fit"], "lead": result["lead"],
            }
            self.lidar_anchor_vote = None
            self.fit_refreshed_at = 0.
            self.verified_view = None
            self.epoch += 1
        print("G1 map alignment anchored from the LiDAR alone (Auto-calibrate)", odom_epoch, again["xy"], result["fit"],
              result["lead"], flush=True)
        return {**result, "status": "lidar"}

    def refresh_fit(self, epoch, now=None, search=None, force=False):
        """Anchored, idle and still: re-score her placement on her latest scans (FIT_REFRESH_S). True when updated.

        A whole-scan search runs. When its best spot is her current placement, that fit and the best fit at a
        different place (other_place_best) become the confidence; when the best is somewhere else, her current
        placement's own score is reported against it, so the walk gate sees the doubt instead of a stale pass.
        """
        now = time.monotonic() if now is None else now
        with self.lock, self.engine.lock:
            anchor = self.anchor
            transform = getattr(self.engine, "transform", None)
            if (not anchor or not self.odom_epoch or anchor["odom_epoch"] != self.odom_epoch or self.epoch != epoch
                    or transform is None or getattr(self.engine, "state", None) != "placed" or self.state is None
                    or self.state[2] != "idle"
                    or (not force and (now - self.still_at < LIDAR_ANCHOR_STILL_S
                                       or now - getattr(self, "fit_refreshed_at", 0.) < FIT_REFRESH_S))):
                return False
            self.fit_refreshed_at = now
            pose = self.state[0]
        try:
            ranked = (search or self.whole_scan_search)()
            here = site_place(pose, transform)
            own = None if ranked and same_place(site_place(pose, ranked[0][1]), here) else \
                float(self.engine.field.quality(self.source(), transform))
        except Exception:
            return False
        if not ranked:
            return False
        best = float(ranked[0][0])
        confidence = {"best": round(best, 3), "runner_up": round(other_place_best(ranked, pose, here), 3)} \
            if own is None else {"best": round(own, 3), "runner_up": round(max(best, own), 3)}
        with self.lock, self.engine.lock:
            if self.epoch != epoch or getattr(self.engine, "transform", None) is not transform:
                return False
            self.engine.confidence = confidence
            self.engine.last_fit = (transform, confidence["best"], confidence["runner_up"])
        return True

    def whole_scan_search(self):
        """A fresh LiDAR search over the whole scan on her newest scans, ignoring any anchor: [(fit, transform)]."""
        source = dict(self.source())
        if source.get("site_anchor") is not None:
            source["site_anchor"] = None
            with self.lock:
                scans = list(self.samples)[-PLACEMENT_SEARCH_SCANS:]
            source["tall"], source["low"] = structural_cells(scans)
        return self.engine.field.locate_candidates(source)

    def release_stale_anchor(self, epoch, now=None):
        """Drop an anchor whose window no longer matches her walls (see ANCHOR_RELEASE_*). True when dropped.

        Walking requires a newly verified placement after the anchor is dropped.
        """
        now = time.monotonic() if now is None else now
        with self.lock, self.engine.lock:
            anchor = self.anchor
            anchored = bool(anchor and self.odom_epoch and anchor["odom_epoch"] == self.odom_epoch)
            lost = (anchored and self.epoch == epoch and self.is_fresh() and self.state is not None
                    and self.state[2] == "idle" and now - self.still_at >= ANCHOR_RELEASE_STILL_S
                    and getattr(self.engine, "state", None) in ("unsure", "locating"))
            if not lost:
                self.anchor_weak_since = None
                return False
            if self.anchor_weak_since is None:
                self.anchor_weak_since = now
            if now - self.anchor_weak_since < ANCHOR_RELEASE_AFTER_S:
                return False
            self._drop_anchor("walls_no_longer_match", anchor)
        print("G1 anchor released: her walls no longer match where she was anchored", self.odom_epoch, flush=True)
        return True

    def _drop_anchor(self, reason, anchor):
        """Caller holds self.lock and self.engine.lock."""
        fit = getattr(self.engine, "last_fit", None)
        self.last_anchor_release = {
            "at": round(time.time(), 1), "odom_epoch": self.odom_epoch, "reason": reason,
            "anchor_source": (anchor or {}).get("source", "operator"),
            "best_fit": round(float(fit[1]), 3) if fit else None,
        }
        self.anchor = None
        self.anchor_weak_since = None
        self.verified_view = None
        self.camera_tiebreak_at = 0.
        self.epoch += 1

    def auto_calibrate(self, request, wait=time.sleep, clock=time.monotonic):
        """Place the G1 without an operator's mark: LiDAR over the whole scan, then the room cameras if needed.

        - A healthy anchor (anchored this odometry session and her walls match inside it) is kept.
        - A missing or stale one is dropped and a whole-scan LiDAR search runs. If it is strong and clear
          (LIDAR_ANCHOR_*) and a second search ~2 s later agrees, she is anchored from the LiDAR alone.
        - Otherwise, when room cameras are set up, the camera check runs at once (no cooldown).
        Moves nothing.
        """
        self.check_site(request)
        with self.lock, self.engine.lock:
            if (not self.is_fresh() or self.state is None or self.state[2] != "idle"
                    or clock() - self.still_at < CAMERA_TIEBREAK_STILL_S):
                raise G1Refusal("g1_recalibration_requires_idle", self.alignment_checks())
            anchor = self.anchor
            anchored = bool(anchor and self.odom_epoch and anchor["odom_epoch"] == self.odom_epoch)
            current = self.epoch
        # A placement is kept only when a fresh score passes the walk gate; otherwise she is placed again.
        if anchored:
            self.refresh_fit(current, force=True)
        with self.lock, self.engine.lock:
            anchor = self.anchor
            anchored = bool(anchor and self.odom_epoch and anchor["odom_epoch"] == self.odom_epoch)
            confidence = getattr(self.engine, "confidence", None) or {}
            best, second = float(confidence.get("best") or 0), float(confidence.get("runner_up") or 0)
            walkable = lidar_fit_verdict(best, second) is None or (
                (anchor or {}).get("source") == "camera_tiebreak" and best >= CAMERA_WALK_MIN_FIT
                and best - second >= LIDAR_ANCHOR_MIN_LEAD)
            if (anchored and walkable and getattr(self.engine, "state", None) == "placed"
                    and self.epoch == getattr(self, "aligned_epoch", None)):
                return {"accepted": True, "status": "already_anchored", "released": False,
                        "camera_name": anchor.get("camera_name"), "source": anchor.get("source", "operator"),
                        "best_fit": confidence.get("best"), "lead": round(best - second, 3), "min_fit": LIDAR_ANCHOR_MIN_FIT}
            if anchored:
                self._drop_anchor("auto_calibrate", anchor)
            else:
                self.epoch += 1   # a fresh whole-scan search, not a placement made before this request
            # Keep the automatic loop from running its own camera check meanwhile; this request runs one now.
            self.camera_tiebreak_at = clock()
            self.last_camera_tiebreak = None
            epoch = self.epoch
        deadline = clock() + AUTO_CALIBRATE_SEARCH_WAIT_S
        while True:
            with self.lock, self.engine.lock:
                searched = (getattr(self, "aligned_epoch", None) == epoch
                            and getattr(self.engine, "last_candidates", None) is not None)
            if searched or clock() >= deadline:
                break
            wait(.25)
        lidar = self.confirm_lidar_now(epoch, wait, clock) if searched else {"status": "no_candidates"}
        placed_meanwhile = self.anchored_since(epoch)
        if placed_meanwhile and lidar["status"] != "lidar":
            # The automatic check (LiDAR or camera) anchored her while this request was confirming: same verdict.
            return {"accepted": True, "status": "lidar" if placed_meanwhile.get("source") == "lidar" else "confirmed",
                    "released": anchored, "source": placed_meanwhile.get("source"),
                    "camera_name": placed_meanwhile.get("camera_name"), "best_fit": placed_meanwhile.get("fit", lidar.get("fit")),
                    "lead": placed_meanwhile.get("lead", lidar.get("lead")), "min_fit": LIDAR_ANCHOR_MIN_FIT,
                    "min_lead": LIDAR_ANCHOR_MIN_LEAD, "wall_cells": lidar.get("wall_cells")}
        if lidar["status"] == "lidar":
            return {"accepted": True, "status": "lidar", "released": anchored, "source": "lidar",
                    "best_fit": lidar["fit"], "lead": lidar["lead"], "min_fit": LIDAR_ANCHOR_MIN_FIT,
                    "min_lead": LIDAR_ANCHOR_MIN_LEAD, "wall_cells": lidar.get("wall_cells")}
        cameras = getattr(self, "camera_tiebreak_fn", None) is not None
        placed = searched and cameras and self.try_camera_tiebreak(epoch, force=True)
        with self.lock, self.engine.lock:
            record = dict(self.last_camera_tiebreak or {})
            fit = getattr(self.engine, "last_fit", None)
            candidates = getattr(self.engine, "last_candidates", None)
            count = len(self.engine.source["tall"]) if getattr(self.engine, "source", None) is not None else 0
        best = float(fit[1]) if fit else None
        if placed:
            status = "confirmed"
        elif not searched:
            status = "no_candidates"
        elif not cameras:
            status = lidar["status"]          # the LiDAR's own reason: no camera to fall back on
        else:
            status = record.get("status") or ("no_candidates" if not candidates else "not_ready")
        return {"accepted": bool(placed), "status": status, "reason": record.get("reason"), "released": anchored,
                "camera_name": record.get("camera_name"), "checked": len(record.get("checked") or []),
                "best_fit": None if best is None else round(best, 3), "lead": lidar.get("lead"),
                "min_fit": CAMERA_TIEBREAK_MIN_FIT if cameras else LIDAR_ANCHOR_MIN_FIT,
                "min_lead": LIDAR_ANCHOR_MIN_LEAD, "lidar_status": lidar["status"], "wall_cells": count}

    def motion_pose(self):
        fit = self.engine.transform
        if (not self.is_fresh() or self.epoch != self.aligned_epoch or self.engine.state != "placed"
                or not fit or not self.can_walk(fit)):
            raise G1Refusal("alignment_unverified", self.alignment_checks())
        start = np.asarray(self.state[0][:2])
        return fit, start, rotation(fit["yaw_rad"]), np.asarray(fit["translation_xy_m"])

    def preview(self, request):
        self.check_site(request)
        if request.get("floor_colors") is True:
            return {**self.engine.identity, "read_only": True, **self.floor_colors}
        if request.get("door") is not None:
            with self.lock, self.engine.lock:
                fit, start, rot, offset = self.motion_pose()
                placement_id = self.placement_id(fit)
            begin = rot @ start + offset
            line_up, through = self.door_line(request["door"], begin)
            return {**self.engine.identity, "placement_id": placement_id, "read_only": True, "door": request["door"],
                    "line_up_xy_m": line_up.tolist(), "through_xy_m": through.tolist(),
                    "distance_to_line_up_m": math.dist(begin, line_up)}
        coverage = request.get("coverage") is True
        goal = None if coverage else self.read_goal(request)
        with self.lock, self.engine.lock:
            fit, start, rot, offset = self.motion_pose()
            live = self.fresh_grid(required=False)
            grid_age = self.grid_age()
            placement_id = self.placement_id(fit)
        begin = rot @ start + offset
        result = {**self.engine.identity, "placement_id": placement_id, "read_only": True}
        if coverage:
            first_points, destinations = [], []
            if live is not None:
                first_points = available_points(self.room_floor, self.fixed_floor, begin, rot, offset, live)
                destinations = destination_spans(occupied_site_floor(self.safe_floor, rot, offset, live), first_points)
            planned_floor = destination_spans(self.floor_plan_preview, (begin,))
            return {**result, "map_xy_m": mapped_points(self.fixed_floor, begin),
                    "available_xy_m": first_points, "destination_rows": destinations,
                    "floor_plan_rows": planned_floor, "cell_m": RES}
        path, next_point, reason = [], None, "live_lidar_grid_unavailable"
        checks = []
        goal_odom = rot.T @ (goal - offset)
        obstacle_limit = LIDAR_CLEARANCE_M + RES / math.sqrt(2)
        mapped_distance = obstacle_distance(self.mapped_obstacles, goal, goal)
        live_obstacles = live.occupied_points() if live is not None else np.empty((0, 2))
        live_distance = obstacle_distance(live_obstacles, goal_odom, goal_odom)
        if mapped_distance is not None and mapped_distance <= obstacle_limit:
            reason = "g1_goal_mapped_obstacle"
            checks.append(check("Distance to mapped obstruction", mapped_distance, obstacle_limit, "m", minimum=True))
        elif live_distance is not None and live_distance <= obstacle_limit:
            reason = "g1_goal_lidar_obstacle"
            checks.append(check("Distance to LiDAR obstruction", live_distance, obstacle_limit, "m", minimum=True))
        elif live is not None:
            try:
                path, next_point, reason = preview_path(self.room_floor, self.safe_floor, begin, goal, rot, offset, live,
                                                       fixed_floor=self.fixed_floor, fixed_safe_floor=self.fixed_safe_floor)
            except NavigationRefused as problem:
                reason = str(problem)
        preview_only = next_point is None and reason != "arrived"
        if reason == "live_lidar_grid_unavailable":
            checks.append(check("BI grid age", grid_age, MAX_GRID_AGE, "s"))
        if preview_only and not path:
            roomy = getattr(self, "floor_plan_roomy", None)
            path = ((floor_plan_path(self.fixed_floor, roomy, begin, goal) if roomy is not None else [])
                    or floor_plan_path(self.fixed_floor, self.floor_plan_preview, begin, goal))
        robot_check = None
        if preview_only and path and reason in ("g1_next_leg_unverified", "no_known_free_route",
                                                "live_lidar_grid_unavailable", "g1_goal_clearance"):
            # This is a candidate only. The robot verifies observed clear floor
            # against its own current grid before accepting any motion command.
            mapped_steps, best_gap = 0, None
            for point in next_step_candidates(np.asarray(path)):
                if not clear_robot_checked_step(self.fixed_floor, begin, point):
                    continue
                mapped_steps += 1
                distance = obstacle_distance(live_obstacles, start, rot.T @ (point - offset))
                if distance is not None and distance <= obstacle_limit:
                    best_gap = distance if best_gap is None else max(best_gap, distance)
                    continue
                robot_check = point.tolist()
                break
            if robot_check is None:
                if not mapped_steps:
                    checks.append(check("Mapped first steps on previewed route", 0, 1, minimum=True))
                elif best_gap is not None:
                    checks.append(check("Best first-step distance to a LiDAR obstruction", best_gap, obstacle_limit,
                                        "m", minimum=True))
        return {**result, "path_xy_m": path, "next_xy_m": next_point, "robot_check_xy_m": robot_check,
                "reason": reason, "preview_only": preview_only, "checks": checks}

    def grid_age(self):
        return time.monotonic() - self.live_grid[0] if self.live_grid else None

    def fresh_grid(self, *, required=True):
        age = self.grid_age()
        if age is None or age > MAX_GRID_AGE:
            if required:
                raise G1Refusal("live_lidar_grid_unavailable", [check("BI grid age", age, MAX_GRID_AGE, "s")])
            return None
        return self.live_grid[1]

    def door_line(self, name, begin):
        """Line-up point and far-side point for a doorway step, in room coordinates."""
        if name not in self.open_doors:
            raise ValueError("g1_door_not_open")
        door = next((d for d in self.engine.field.doors if str(d["id"]).rsplit("/", 1)[-1] == name), None)
        if door is None:
            raise ValueError("g1_door_not_open")
        a, b = np.asarray(door["a"], dtype=float), np.asarray(door["b"], dtype=float)
        centre, along = (a + b) / 2, (b - a) / np.linalg.norm(b - a)
        normal = np.array([-along[1], along[0]])
        if normal @ (begin - centre) < 0:
            normal = -normal                      # points to the side she is on
        return centre + normal * DOOR_LINE_UP_M, centre - normal * DOOR_THROUGH_M

    def plan_door(self, request):
        """A doorway step: a straight line through the middle of a door Oliver has opened for the G1."""
        self.check_site(request)
        with self.lock, self.engine.lock:
            fit, start, rot, offset = self.motion_pose()
            if request.get("placement_id") is not None and request["placement_id"] != self.placement_id(fit):
                raise ValueError("alignment_changed")
            begin = rot @ start + offset
            line_up, through = self.door_line(request.get("door"), begin)
            away = math.dist(begin, line_up)
            if away > DOOR_LINE_UP_REACH_M:
                raise G1Refusal("g1_door_not_lined_up", [check("Distance to the doorway line-up point", away,
                                                                 DOOR_LINE_UP_REACH_M, "m")])
            self.engine.hold_until = max(self.engine.hold_until, self.engine.clock() + 50)
            return {"odom_epoch": self.odom_epoch, "start_xy": start.tolist(), "doorway": True,
                    "line_start": (rot.T @ (line_up - offset)).tolist(), "goal": (rot.T @ (through - offset)).tolist(),
                    "placement_id": self.placement_id(fit)}

    def plan(self, request):
        if request.get("doorway") is True:
            return self.plan_door(request)
        goal = self.read_goal(request)
        with self.lock, self.engine.lock:
            fit, start, rot, offset = self.motion_pose()
            if request.get("placement_id") is not None and request["placement_id"] != self.placement_id(fit):
                raise ValueError("alignment_changed")
            placement_id = self.placement_id(fit)
            begin = rot @ start + offset
            length = math.dist(goal, begin)
            if not MIN_WALK_M <= length <= MAX_WALK_M:
                minimum = length < MIN_WALK_M
                raise G1Refusal("goal_outside_short_walk", [
                    check("Step length", length, MIN_WALK_M if minimum else MAX_WALK_M, "m", minimum=minimum)
                ])
            odom_goal = rot.T @ (goal - offset)
            robot_check = request.get("robot_check") is True
            if robot_check:
                if request.get("placement_id") is None:
                    raise ValueError("alignment_changed")
                if not clear_robot_checked_step(self.fixed_floor, begin, goal):
                    raise ValueError("route_not_clear_on_site")
                live = self.fresh_grid(required=False)
                if live is not None:
                    distance = obstacle_distance(live.occupied_points(), start, odom_goal)
                    limit = LIDAR_CLEARANCE_M + RES / math.sqrt(2)
                    if distance is not None and distance <= limit:
                        raise G1Refusal("g1_confirmed_obstacle", [
                            check("Step distance to a LiDAR obstruction", distance, limit, "m", minimum=True)
                        ])
            elif not clear_site_segment(self.room_floor, begin, goal):
                furniture_only = clear_site_segment(self.fixed_floor, begin, goal)
                exits_margin = (not clear_site_segment(self.room_floor, begin, begin)
                                and clear_exit_segment(self.room_floor, begin, goal,
                                                       start_clearance(self.room_floor, begin)))
                if request.get("placement_id") is None or not (furniture_only or exits_margin):
                    raise ValueError("route_not_clear_on_site")
                if not self.fresh_grid().clear(start, odom_goal):
                    raise ValueError("g1_next_leg_unverified")
            self.engine.hold_until = max(self.engine.hold_until, self.engine.clock() + 12)
            return {"odom_epoch": self.odom_epoch, "start_xy": start.tolist(),
                    "goal": odom_goal.tolist(), "placement_id": placement_id}

    def alignment_checks(self):
        """Read the current measurements with both the localizer and engine locked."""
        now = time.monotonic()
        checks = [check(label, now - at if at else None, MAX_AGE, "s") for label, at in (
            ("BI pose age", self.state_at), ("BI wall scan age", self.scan_at), ("Odometry frame age", self.frames_at),
        )]
        checks.append(check("Robot LiDAR packet age (latest sample)", self.packet_age, ONBOARD_PACKET_LIMIT_S, "s"))
        source = self.engine.source
        min_tall, min_score, min_margin = self.engine.placement_limits(source)
        checks.append(check("Wall cells", len(source["tall"]) if source else None, min_tall, minimum=True))
        if self.engine.last_fit is not None:
            candidate, best, second = self.engine.last_fit
            checks.extend((check("Wall fit", best, min_score, minimum=True),
                           check("Wall fit lead", best - second, min_margin, minimum=True)))
            anchor = self.anchor
            if best > 0 and anchor and self.odom_epoch == anchor["odom_epoch"]:
                fit = self.engine.transform or candidate
                xy = to_site([anchor["odom_xy"]], fit)[0]
                yaw_delta = math.remainder(fit["yaw_rad"] + anchor["odom_yaw"] - anchor["site_yaw"], 2 * math.pi)
                checks.extend((check("Anchor position error", math.dist(xy, anchor["site_xy"]), anchor["margin_m"], "m"),
                               check("Anchor heading error", abs(math.degrees(yaw_delta)),
                                     math.degrees(anchor["yaw_margin"]), "°")))
        return checks

    def status(self, *, passive=False):
        with self.lock:
            live = bool(self.is_fresh())
            state = self.state
            observed_at_ms = self.observed_at_ms if passive and live else None
            same_epoch = self.epoch == self.aligned_epoch
            odom_epoch = self.odom_epoch
            recent_wall_view = self.verified_view is not None and time.monotonic() - self.verified_view.at <= REVERIFY_WINDOW_S
            with self.engine.lock:
                placement = self.engine.state
                fit = self.engine.transform
                confidence = self.engine.confidence
                placement_id = self.placement_id(fit) if fit else None
                anchored = bool(fit and self.can_walk(fit))
                count = len(self.engine.source["tall"]) if self.engine.source is not None else 0
                checks = self.alignment_checks()
        result = {"schema": SCHEMA, **self.engine.identity, "connected": live,
                  "auto_reverify_ready": self.auto_reverify and recent_wall_view,
                  "placement": placement if live and same_epoch else "waiting",
                  "pose": None, "confidence": confidence if same_epoch else None,
                  "tall_cells": count if same_epoch else 0, "navigation_ready": False,
                  "navigation_reason": "alignment_unverified", "alignment_checks": checks,
                  "room_map": {"recordings": self.room_map_frames, "wall_score_now": self.room_map_score,
                               "walls_from_map": self.room_map_walls},
                  **({"camera_tiebreak": self.last_camera_tiebreak} if getattr(self, "last_camera_tiebreak", None) else {}),
                  **({"anchor_release": self.last_anchor_release} if getattr(self, "last_anchor_release", None) else {}),
                  **({"anchor_source": (self.anchor or {}).get("source", "operator")}
                     if self.anchor and self.anchor.get("odom_epoch") == odom_epoch else {})}
        if passive:
            result["observed_at_ms"] = observed_at_ms
        if live and same_epoch:
            result["mode"] = state[2]
            if fit is not None and placement == "placed":
                x, y, heading = state[0]
                xy = rotation(fit["yaw_rad"]) @ [x, y] + fit["translation_xy_m"]
                yaw = heading + fit["yaw_rad"]
                result["odom_epoch"] = odom_epoch
                result["walk_alignment"] = anchored
                result["placement_id"] = placement_id
                result["pose"] = {"x": float(xy[0]), "y": float(xy[1]),
                                  "yaw_rad": math.atan2(math.sin(yaw), math.cos(yaw))}
                if anchored and not passive:
                    self.record_room_map(fit, checks)
        return result

    def strong_match(self, checks):
        """A placement good enough to write into the long-running map, not merely good enough to walk on."""
        value = {c["label"]: c["value"] for c in checks}
        try:
            return (value["Wall fit"] >= ROOM_MAP_MIN_FIT
                    and value["Anchor position error"] <= ROOM_MAP_MAX_ANCHOR_M
                    and value["Anchor heading error"] <= ROOM_MAP_MAX_ANCHOR_DEG)
        except (KeyError, TypeError):
            return False

    def record_room_map(self, fit, checks=()):
        """Add the G1's current LiDAR grid to a long-running map of the room.

        Oliver, 2026-12-02: the room barely changes, so keep what the G1 sees on every
        visit. Only while the placement is verified, so a bad fit cannot smear the map.
        Each cell counts how often it was seen free and how often occupied. Recording
        only: nothing plans from this file yet.
        """
        now = time.monotonic()
        if not self.recording or now - self.room_map_at < ROOM_MAP_EVERY_S:
            return
        # A run placed 0.3-0.5 m off would be written as a second, shifted copy of the
        # walls, and more runs would only add more copies. Record strong matches only.
        if not self.strong_match(checks):
            return
        with self.lock:
            # The match is only re-scored once she stands still, so while she moves the
            # last score is stale. Record standing sweeps only.
            if self.state is None or self.state[2] != "idle" or now - self.still_at < ROOM_MAP_STILL_S:
                return
            live = self.live_grid
            if live is None or now - live[0] > MAX_GRID_AGE:
                return
            grid = live[1]
            source = self.engine.source
            tall = np.asarray(source["tall"], dtype=float).reshape(-1, 2) if source is not None else np.empty((0, 2))
        # The score in the checks is from the last full search and goes stale while a
        # placement is kept. Score the walls she sees right now against this placement.
        self.room_map_score = self.engine.field.score(tall, fit) if len(tall) else 0.
        if self.room_map_score < ROOM_MAP_MIN_NOW:
            return
        with self.lock:
            if self.live_grid is not live:
                return
        self.room_map_at = now
        rot, offset = rotation(fit["yaw_rad"]), np.asarray(fit["translation_xy_m"])
        added = False
        layers = [("free", (np.argwhere(grid.log_odds < -.7) + .5) * RES + grid.origin),
                  ("occupied", (np.argwhere(grid.log_odds > .7) + .5) * RES + grid.origin),
                  ("tall", tall)]  # wall-height returns: what a placement is matched against
        for name, points in layers:
            if not len(points):
                continue
            cells = np.floor((points @ rot.T + offset - ORIGIN) / RES).astype(int)
            cells = np.unique(cells[((cells >= 0) & (cells < self.room_map[name].shape[0])).all(axis=1)], axis=0)
            counts = self.room_map[name]
            counts[cells[:, 0], cells[:, 1]] = np.minimum(counts[cells[:, 0], cells[:, 1]] + 1, 65535)
            added = True
        if not added:
            return
        self.room_map_frames += 1
        if now - self.room_map_saved_at >= ROOM_MAP_SAVE_S:
            self.room_map_saved_at = now
            try:
                ROOM_MAP_FILE.parent.mkdir(exist_ok=True)
                temporary = ROOM_MAP_FILE.with_suffix(".tmp.npz")
                np.savez_compressed(temporary, free=self.room_map["free"], occupied=self.room_map["occupied"],
                                    tall=self.room_map["tall"],
                                    frames=self.room_map_frames, origin_m=ORIGIN, cell_m=RES,
                                    site=json.dumps(self.engine.identity))
                temporary.replace(ROOM_MAP_FILE)
            except OSError:
                pass

    def receive(self, stopping):
        while not stopping.is_set():
            self.reset()
            try:
                with connect(self.url, subprotocols=["foxglove.sdk.v1"], open_timeout=3,
                             max_size=2_000_000, close_timeout=1) as connection:
                    scan_type = grid_type = None
                    while not stopping.is_set():
                        raw = connection.recv(timeout=2)
                        if isinstance(raw, str):
                            event = json.loads(raw)
                            if event.get("op") != "advertise":
                                continue
                            subscriptions = []
                            for channel in event["channels"]:
                                if channel["topic"] == "/scan" and channel["encoding"] == "protobuf":
                                    schema = FileDescriptorSet.FromString(base64.b64decode(channel["schema"]))
                                    scan_type = GetMessages(schema.file)["foxglove.PointCloud"]
                                    subscriptions.append({"id": 1, "channelId": channel["id"]})
                                elif channel["topic"] == "/nav/state" and channel["encoding"] == "json":
                                    subscriptions.append({"id": 2, "channelId": channel["id"]})
                                elif channel["topic"] == "/map_live" and channel["encoding"] == "protobuf":
                                    schema = FileDescriptorSet.FromString(base64.b64decode(channel["schema"]))
                                    grid_type = GetMessages(schema.file)["foxglove.Grid"]
                                    subscriptions.append({"id": 3, "channelId": channel["id"]})
                            if subscriptions:
                                connection.send(json.dumps({"op": "subscribe", "subscriptions": subscriptions}))
                        elif len(raw) > 13 and raw[0] == 1:
                            subscription = struct.unpack_from("<I", raw, 1)[0]
                            if subscription == 1 and scan_type:
                                self.add_scan(scan_type.FromString(raw[13:]))
                            elif subscription == 2:
                                self.add_state(json.loads(raw[13:]))
                            elif subscription == 3 and grid_type:
                                grid = LiveGrid.decode(grid_type.FromString(raw[13:]))
                                with self.lock:
                                    if self.state:
                                        self.live_grid = (time.monotonic(), grid)
            except Exception as error:
                print("G1 LiDAR link:", type(error).__name__, flush=True)
            stopping.wait(1)

    def start(self, stopping):
        for worker in (self.receive, self.align):
            threading.Thread(target=worker, args=(stopping,), daemon=True).start()


def camera_observations(path, identity, now=None):
    """Read fresh camera observations exported by a room camera collector."""
    from site_camera import SiteCameraPose
    now = time.time() if now is None else now
    rows = json.loads(Path(path).read_text())
    if not isinstance(rows, list) or len(rows) > 16:
        raise ValueError("Expected at most 16 camera observations")
    cameras = []
    for row in rows:
        pose = SiteCameraPose(row["calibration"])
        if any(getattr(pose, field) != identity[field] for field in ("site_id", "model_revision", "model_sha256")):
            continue
        received = float(row.get("source_received_at", 0))
        data_url = row.get("raw_data_url", "")
        if not 0 <= now - received <= CAMERA_TIEBREAK_FRAME_MAX_AGE_S or not row.get("frame_id"):
            continue
        if not isinstance(data_url, str) or not data_url.startswith("data:image/jpeg;base64,") or len(data_url) > 8_000_000:
            continue
        cameras.append({"camera_id": pose.camera_id, "camera_name": row.get("camera_name", pose.camera_id),
                        "pose": pose, "frame_id": row["frame_id"], "source_received_at": received,
                        "raw_data_url": data_url})
    return cameras


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--preview", type=Path, required=True)
    parser.add_argument("--lidar", required=True)
    parser.add_argument("--anchor", type=Path)
    parser.add_argument("--auto-reverify", action="store_true", help="Reverify live alignment across a short, stationary mapper restart.")
    parser.add_argument("--route-preferences", type=Path, help="Site revision and passages to avoid when planning G1 routes.")
    parser.add_argument("--port", type=int, default=15183)
    parser.add_argument("--camera-observations", type=Path, help="JSON file of fresh camera observations and room calibrations for passive pose recovery.")
    args = parser.parse_args()
    anchor = json.loads(args.anchor.read_text()) if args.anchor else None
    preferences = json.loads(args.route_preferences.read_text()) if args.route_preferences else None
    localizer = G1SiteLocalization(json.loads(args.preview.read_text()), args.lidar,
                                   anchor=anchor, auto_reverify=args.auto_reverify, route_preferences=preferences)
    if args.camera_observations:
        localizer.camera_tiebreak_fn = lambda candidates, xy, yaw: select_camera_tiebreak(
            candidates, xy, yaw, camera_observations(args.camera_observations, localizer.engine.identity))
    localizer.recording = True
    stopping = threading.Event()
    localizer.start(stopping)

    class Handler(BaseHTTPRequestHandler):
        def send_json(self, status, result):
            payload = json.dumps(result, allow_nan=False).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(payload)

        def do_GET(self):
            if self.path == "/floor-colors":
                self.send_json(200, localizer.preview({**localizer.engine.identity, "floor_colors": True}))
                return
            if self.path not in ("/pose", "/pose/observation"):
                self.send_error(404)
                return
            self.send_json(200, localizer.status(passive=self.path == "/pose/observation"))

        def do_POST(self):
            if self.path not in ("/plan", "/route", "/recalibrate", "/auto-calibrate", "/doors"):
                self.send_error(404)
                return
            try:
                length = int(self.headers.get("Content-Length", "0"))
                if not 0 < length <= 2048:
                    raise ValueError("invalid_goal")
                request = json.loads(self.rfile.read(length))
                if not isinstance(request, dict):
                    raise ValueError("invalid_goal")
                if self.path == "/doors":
                    with localizer.lock, localizer.engine.lock:
                        if request.get("site_id") != localizer.engine.identity["site_id"] or request.get("model_revision") != localizer.engine.identity["model_revision"]:
                            raise ValueError("site_mismatch")
                        if not localizer.is_fresh() or localizer.engine.source is None or localizer.engine.transform is None:
                            raise ValueError("door_observations_unavailable")
                        result = {"doors": localizer.engine.field.door_states(localizer.engine.source, localizer.engine.transform)}
                else:
                    operation = {"/route": localizer.preview, "/plan": localizer.plan, "/recalibrate": localizer.recalibrate,
                                 "/auto-calibrate": localizer.auto_calibrate}
                    result = operation[self.path](request)
                self.send_json(200, result)
            except G1Refusal as error:
                self.send_json(409, {"error": str(error), "checks": error.checks})
            except ValueError as error:
                self.send_json(409, {"error": str(error)})

        def log_message(self, *args):
            pass

    with ThreadingHTTPServer(("127.0.0.1", args.port), Handler) as server:
        try:
            server.serve_forever()
        finally:
            stopping.set()
