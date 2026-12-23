"""Metric scan geometry for rendered localization tests, independent of house robots."""
import hashlib
import json
import math
from pathlib import Path
import xml.etree.ElementTree as ET

import numpy as np


COLORS = {"Wall": (.72, .75, .72), "Floor": (.83, .79, .69), "Sofa": (.40, .52, .43),
          "Chair": (.56, .42, .30), "Table": (.58, .43, .29), "Storage": (.66, .58, .44),
          "Television": (.12, .15, .16), "Refrigerator": (.8, .83, .8), "Sink": (.60, .68, .69)}


class SiteScene:
    def __init__(self, data):
        if data.get("schema") != "wendy.house-site.v1":
            raise ValueError("unsupported house site")
        self.data, self.preview = data, data["preview"]
        self.floor = float(data["floor_z"])
        self.boxes = data["boxes"]
        self.bounds = np.array(self.preview["bounds"], dtype=float)[:, :2]
        self.triangles = np.array([[mesh["vertices"][i][:2] for i in tri]
                                   for mesh in self.preview["meshes"] if mesh["category"] == "Floor"
                                   for tri in mesh["triangles"]])
        if not len(self.triangles) or not np.isfinite(self.bounds).all() or np.max(np.ptp(self.bounds, axis=0)) > 40:
            raise ValueError("site requires a finite floor within 40 metres")

    @classmethod
    def load(cls, directory):
        return cls(json.loads((Path(directory) / "site-scene.json").read_text()))

    def summary(self):
        keys = ("site_id", "model_revision", "model_sha256", "archive_sha256", "reference_frames",
                "reference_landmarks", "saved_cameras", "categories", "coordinate_frame", "bounds")
        return {key: self.preview[key] for key in keys} | {
            "name": self.data["display_name"], "floor_z": self.floor,
            "source": "imported_wendysite", "test_views": "rendered", "live_cameras": 0,
            "raw_reference_images_available": False, "navigation_ready": False}

    def contains_floor(self, xy):
        p = np.asarray(xy)
        a = self.triangles
        b = np.roll(a, -1, axis=1)
        signs = (b[:, :, 0]-a[:, :, 0])*(p[1]-a[:, :, 1]) - (b[:, :, 1]-a[:, :, 1])*(p[0]-a[:, :, 0])
        on_floor = ((signs.min(axis=1) >= -1e-8) | (signs.max(axis=1) <= 1e-8)) & (np.ptp(signs, axis=1) > 1e-8)
        return bool(on_floor.any())

    def camera_clear(self, xy, height, clearance=.04):
        """A camera can be above furniture; robot floor clearance cannot decide this."""
        if not self.contains_floor(xy) or not np.isfinite([*xy, height]).all():
            return False
        for box in self.boxes:
            if abs(height-box['z']) > box['size'][2]+clearance:
                continue
            dx, dy = np.asarray(xy)-[box['x'], box['y']]
            c, s = math.cos(box['a']), math.sin(box['a'])
            if abs(c*dx+s*dy) < box['size'][0]+clearance and abs(-s*dx+c*dy) < box['size'][1]+clearance:
                return False
        return True

    def valid_pose(self, xy):
        p = np.asarray(xy)
        if not self.contains_floor(p):
            return False
        for box in self.boxes:
            if box["z"] + box["size"][2] < .15:
                continue
            dx, dy = p - [box["x"], box["y"]]
            c, s = math.cos(box["a"]), math.sin(box["a"])
            u, v = c*dx+s*dy, -s*dx+c*dy
            if math.hypot(max(0, abs(u)-box["size"][0]), max(0, abs(v)-box["size"][1])) < .25:
                return False
        return True

    def tiles(self, size=.5):
        lo, hi = self.bounds
        return [(i*size, j*size) for i in range(math.floor(lo[0]/size), math.ceil(hi[0]/size))
                for j in range(math.floor(lo[1]/size), math.ceil(hi[1]/size))
                if any(self.valid_pose((i*size+dx*size, j*size+dy*size))
                       for dx in (.15, .5, .85) for dy in (.15, .5, .85))]

    def rigs(self):
        # Fixed test cameras chosen from clear floor cells before model training.
        points = np.array([np.array(t)+.25 for t in self.tiles() if self.valid_pose(np.array(t)+.25)])
        if len(points) < 3:
            raise ValueError("site has too little clear floor for camera tests")
        center = points.mean(axis=0)
        chosen = [int(np.argmin(np.linalg.norm(points-center, axis=1)))]
        for _ in range(2):
            distances = np.min(np.linalg.norm(points[:, None]-points[chosen], axis=2), axis=1)
            chosen.append(int(np.argmax(distances)))
        return {f"scan_test_{i+1}": [*points[index].tolist(), math.atan2(*(center-points[index])[::-1])]
                for i, index in enumerate(chosen)}

    def xml(self):
        root = ET.Element("mujoco", model="Imported Wendy site")
        ET.SubElement(root, "compiler", angle="radian")
        visual = ET.SubElement(root, "visual")
        ET.SubElement(visual, "global", offwidth="960", offheight="640")
        asset, world = ET.SubElement(root, "asset"), ET.SubElement(root, "worldbody")
        center = self.bounds.mean(axis=0)
        ET.SubElement(world, "light", pos=f"{center[0]} {center[1]} 6", diffuse=".9 .9 .9", ambient=".25 .25 .25")
        for i, mesh in enumerate(self.preview["meshes"]):
            vertices = np.array(mesh["vertices"], dtype=float)
            vertices[:, 2] -= self.floor
            name = f"scan_{i}"
            ET.SubElement(asset, "mesh", name=name, vertex=" ".join(map(str, vertices.ravel())),
                          face=" ".join(str(v) for triangle in mesh["triangles"] for v in triangle))
            color = COLORS.get(mesh["category"], (.64, .66, .61))
            ET.SubElement(world, "geom", type="mesh", mesh=name, contype="0", conaffinity="0",
                          rgba=" ".join(map(str, (*color, 1))))
        return ET.tostring(root, encoding="unicode")

    def scene_hash(self, camera):
        return hashlib.sha256((self.xml()+json.dumps(camera, sort_keys=True)).encode()).hexdigest()
