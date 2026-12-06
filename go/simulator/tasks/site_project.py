"""Convert a Wendy RoomPlan archive into a metric G1 training scene."""

import argparse
import hashlib
import json
import math
import runpy
import tempfile
from collections import deque
from dataclasses import dataclass
from pathlib import Path
from uuid import UUID

STEP = 0.20


def rotate(x, y, angle):
    c, s = math.cos(angle), math.sin(angle)
    return x * c - y * s, x * s + y * c


def contains(tri, x, y):
    signs = [
        (b[0] - a[0]) * (y - a[1]) - (b[1] - a[1]) * (x - a[0])
        for a, b in zip(tri, tri[1:] + tri[:1])
    ]
    return max(signs) - min(signs) > 1e-8 and (
        min(signs) >= -1e-8 or max(signs) <= 1e-8
    )


def box(mesh, floor):
    points = mesh["vertices"]
    angles = {0.0}
    for face in mesh["triangles"]:
        for i, j in zip(face, face[1:] + face[:1]):
            a, b = points[i], points[j]
            if math.dist(a[:2], b[:2]) > 0.05:
                angles.add(math.atan2(b[1] - a[1], b[0] - a[0]) % (math.pi / 2))

    def fit(angle):
        uv = [rotate(x, y, -angle) for x, y, z in points]
        u, v = zip(*uv)
        return min(u), max(u), min(v), max(v)

    def footprint_area(angle):
        u, U, v, V = fit(angle)
        return (U - u) * (V - v)

    angle = min(
        sorted(angles), key=lambda a: (round(footprint_area(a), 8), round(a, 8))
    )
    u, U, v, V = fit(angle)
    x, y = rotate((u + U) / 2, (v + V) / 2, angle)
    z = [p[2] - floor for p in points]
    return {
        "name": mesh["name"],
        "category": mesh["category"],
        "x": x,
        "y": y,
        "z": (min(z) + max(z)) / 2,
        "a": angle,
        "size": [
            max(0.01, (U - u) / 2),
            max(0.01, (V - v) / 2),
            max(0.01, (max(z) - min(z)) / 2),
        ],
    }


def gap(b, x, y):
    u, v = rotate(x - b["x"], y - b["y"], -b["a"])
    return math.hypot(max(0, abs(u) - b["size"][0]), max(0, abs(v) - b["size"][1]))


def build(preview, profile="g1"):
    if profile not in ("g1", "go2"):
        raise ValueError("Unknown robot profile")
    floors = [m for m in preview["meshes"] if m["category"] == "Floor"]
    if not floors:
        raise ValueError("The scan needs a RoomPlan floor")
    floor = max(p[2] for m in floors for p in m["vertices"])
    triangles = [
        [m["vertices"][i][:2] for i in t] for m in floors for t in m["triangles"]
    ]
    boxes = [
        box(m, floor)
        for m in preview["meshes"]
        if m not in floors and "Isopen: True" not in m["category"]
    ]
    lo, hi = preview["bounds"]
    if max(hi[i] - lo[i] for i in (0, 1)) > 40:
        raise ValueError("Scan exceeds the 40 m training room limit")

    def on_floor(x, y):
        return any(contains(t, x, y) for t in triangles)

    candidates = []
    for i in range(math.ceil(lo[0] / STEP), math.ceil(hi[0] / STEP)):
        for j in range(math.ceil(lo[1] / STEP), math.ceil(hi[1] / STEP)):
            x, y = i * STEP, j * STEP
            if on_floor(x, y):
                candidates.append((min((gap(b, x, y) for b in boxes), default=6), x, y))
    clearance, x, y = max(candidates, default=(0, 0, 0))
    if clearance < 0.50:
        raise ValueError("The scan has no floor point with 0.50 m of spawn clearance")
    origin = [x, y]
    geoms = []
    for n, b in enumerate(boxes):
        b["x"] -= x
        b["y"] -= y
        geoms.append(
            {
                "name": f"surface_{n}",
                "type": "box",
                "size": b["size"],
                "position": [b["x"], b["y"], b["z"]],
                "quaternion": [math.cos(b["a"] / 2), 0, 0, math.sin(b["a"] / 2)],
            }
        )
    obstacles = boxes
    cells = {
        (i, j)
        for i in range(
            math.floor((lo[0] - x) / STEP), math.ceil((hi[0] - x) / STEP) + 1
        )
        for j in range(
            math.floor((lo[1] - y) / STEP), math.ceil((hi[1] - y) / STEP) + 1
        )
        if on_floor(x + i * STEP, y + j * STEP)
        and all(gap(b, i * STEP, j * STEP) > 0.38 for b in obstacles)
    }
    parents = routes(cells, (0, 0))
    if len(parents) < 3:
        raise ValueError("No reachable goal near spawn")
    goals = {"start": [0, 0]}
    for b in boxes:
        if b["category"] not in ("Wall", "Window"):
            cell = min(
                parents,
                key=lambda c: math.dist([v * STEP for v in c], [b["x"], b["y"]]),
            )
            goals[b["name"]] = list(cell)
    goals["practice area"] = list(min(parents, key=lambda c: math.dist(c, (6, 0))))
    for geom in geoms:
        for field in ("size", "position", "quaternion"):
            geom[field] = [round(v, 6) or 0.0 for v in geom[field]]
    scene = {"version": 1, "profile": profile, "geoms": geoms}
    scene_text = json.dumps(scene, separators=(",", ":"))
    revision = hashlib.sha256(b"scene.json\0" + scene_text.encode() + b"\0").hexdigest()
    return scene_text, {
        "name": preview["name"],
        "archive": preview["archive_sha256"],
        "revision": revision,
        "origin": origin,
        "floor_z": floor,
        "boxes": obstacles,
        "goals": goals,
        "step": STEP,
        "cells": sorted(parents),
        "floors": [[[p[0] - x, p[1] - y] for p in t] for t in triangles],
    }


def routes(cells, start):
    if start not in cells:
        return {}
    visit = deque([start])
    parents = {start: None}
    while visit:
        i, j = visit.popleft()
        for cell in ((i + 1, j), (i - 1, j), (i, j + 1), (i, j - 1)):
            if cell in cells and cell not in parents:
                parents[cell] = (i, j)
                visit.append(cell)
    return parents


@dataclass
class ModelOnlySite:
    """WendyOS WENDYST1 consists of a manifest followed directly by its USDZ."""

    site: dict
    model: bytes
    digest: str

    def summary(self):
        return {"name": self.site["name"], "archive_sha256": self.digest}


def read_site(path, reader):
    with path.open("rb") as stream:
        if stream.read(8) != b"WENDYST1":
            return reader.read(path)
        size = int.from_bytes(stream.read(4), "big")
        model_size = path.stat().st_size - 12 - size
        if not (0 < size <= 1048576 and 0 < model_size <= 128 * 1024**2):
            raise ValueError("Invalid WENDYST1 archive lengths")
        manifest = stream.read(size)
        site = json.loads(manifest)
        if (
            not isinstance(site, dict)
            or site.get("version") != 1
            or not isinstance(site.get("cameras"), list)
        ):
            raise ValueError("Invalid site manifest")
        if not isinstance(site.get("name"), str) or not 0 < len(site["name"]) <= 256:
            raise ValueError("Invalid site name")
        UUID(site["id"])
        UUID(site["modelRevision"])
        scale = site["metresPerModelUnit"]
        if type(scale) not in (int, float) or not 0.001 <= scale <= 1000:
            raise ValueError("Invalid site scale")
        model = stream.read(model_size)
        reader.validate_model_assets(model)
        digest = hashlib.sha256(b"WENDYST1" + size.to_bytes(4, "big") + manifest)
        digest.update(model)
        return ModelOnlySite(site, model, digest.hexdigest())


def import_site(archive, profile="g1"):
    script = Path(__file__).with_name("import-wendy-site.py")
    importer = runpy.run_path(str(script))
    site = read_site(archive, importer["SiteArchive"])
    with tempfile.TemporaryDirectory() as work:
        model = Path(work) / "model.usdz"
        model.write_bytes(site.model)
        return build(importer["build_preview"](site, model), profile)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("archive", type=Path)
    p.add_argument("project", type=Path)
    p.add_argument("--profile", choices=["g1", "go2"], default="g1")
    args = p.parse_args()
    scene, room = import_site(args.archive, args.profile)
    args.project.mkdir(parents=True, exist_ok=False)
    (args.project / "scene.json").write_text(scene)
    (args.project / "room.json").write_text(json.dumps(room))
    print(room["name"], room["revision"], list(room["goals"]))
