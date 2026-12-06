"""Deterministic Go2 doorway fixtures for the production Bridge planner.

These are synthetic occupancy observations, not captured office scans or a
Hesai mapper model. Geometry and measurement changes are recorded separately.
"""
import base64
import copy
import hashlib
import json
import math
from pathlib import Path
import sys

import numpy as np

SOURCE = Path(__file__).resolve().parent
if SOURCE.exists():
    sys.path.insert(0, str(SOURCE))
from navigation import Navigator, NavigationRefused
from site_route import SiteRouter, PlacementEpoch, compose, navigation_snapshot

SCENARIOS = {
    "open-080": dict(gap_m=.80, state="open", expectation="arrive"),
    "leaf-obstruction": dict(gap_m=.80, state="open", leaf=True, expectation="arrive"),
    "width-flicker": dict(gap_m=.80, state="open", widths=[.80, .75, .65], expectation="arrive"),
    "closed": dict(gap_m=.80, state="closed", expectation="refuse"),
    "unknown": dict(gap_m=.80, state="unknown", expectation="refuse"),
    "too-narrow": dict(gap_m=.65, state="open", expectation="refuse"),
    "unseen-jambs": dict(gap_m=.80, state="open", self_mask_m=.42, expectation="refuse"),
}


def scenario(name):
    if name not in SCENARIOS:
        raise ValueError("Unknown doorway scenario")
    return {"name": name, **copy.deepcopy(SCENARIOS[name])}


def quad(a, b, category, **extra):
    return dict(category=category, vertices=[[*a, 0], [*b, 0], [*b, 2.2], [*a, 2.2]],
                triangles=[[0, 1, 2], [0, 2, 3]], **extra)


class Fixture:
    def __init__(self, config):
        self.config = config
        self.pose = dict(x=0., y=0., yaw_rad=0.)
        self.scan = 100
        self.goal = [3., 0.]
        # Broad scan opening, with measured jambs defining the real narrower gap.
        self.door = dict(id="door2", name="Door2", a=[1., -1.], b=[1., 1.],
                         width_m=2., state=config["state"])
        floor = dict(category="Floor", vertices=[[-2,-3,0],[5,-3,0],[5,3,0],[-2,3,0]],
                     triangles=[[0,1,2],[0,2,3]])
        self.preview = dict(schema="wendy.site-preview.v1", site_id="doorway-fixture",
                            model_revision=config["name"], model_sha256="a"*64,
                            meshes=[floor, quad([1,-3],[1,-1],"Wall"),
                                    quad([1,1],[1,3],"Wall"),
                                    quad([1,-1],[1,1],"Door",id="door2",name="Door2")])
        self.router = SiteRouter(self.preview, allow_unseen_global=True)
        self.epochs = PlacementEpoch(self.router.identity)
        self.placement = dict(state="placed", transform=dict(yaw_rad=0.,translation_xy_m=[0.,0.]),
                              source=object(), map_age_s=0., scans_published=100, link_down=False,
                              confidence=dict(best=.3, runner_up=.2))
        self.nav = Navigator(self.snapshot, {})
        self.measurements = []

    def boxes(self):
        half = self.config["gap_m"] / 2
        boxes = [dict(name="jamb_lower", type="box", size=[.05,(3-half)/2,1.1],
                      position=[1.,-(3+half)/2,1.1]),
                 dict(name="jamb_upper", type="box", size=[.05,(3-half)/2,1.1],
                      position=[1.,(3+half)/2,1.1])]
        if self.config.get("leaf"):
            boxes.append(dict(name="door_leaf",type="box",size=[.04,.45,1.],position=[1.58,.22,1.]))
        if self.config["state"] == "closed":
            boxes.append(dict(name="closed_door",type="box",size=[.05,half,1.1],position=[1.,0.,1.1]))
        return boxes

    def scene(self):
        return dict(version=1, profile="go2", geoms=self.boxes())

    def grid(self):
        xy = -16 + (np.arange(320) + .5) * .1
        x, y = xy[:,None], xy[None,:]
        cells = np.zeros((320,320),dtype=np.uint8)
        cells[(x>-2)&(x<5)&(y>-3)&(y<3)] = 1
        for b in self.boxes():
            bx,by,_ = b["position"]; sx,sy,_ = b["size"]
            cells[(abs(x-bx)<=sx+.05)&(abs(y-by)<=sy)] = 2
        widths = self.config.get("widths")
        if widths and self.pose["x"] > .5:
            width = widths[min(len(widths)-1, max(0, int((self.pose["x"]-.5)/.25)))]
            cells[(abs(x-1)<=.1)&(abs(y)>=width/2)&(abs(y)<1)] = 2
        mask = self.config.get("self_mask_m")
        if mask:
            # Missing nearby observations stay unknown, never become free space.
            cells[(x-self.pose["x"])**2+(y-self.pose["y"])**2 < mask**2] = 0
        return cells

    def snapshot(self):
        self.scan += 1
        raw = self.grid().tobytes()
        live = dict(schema="wendy.go2-map.v1", map_epoch="00000000-0000-4000-8000-000000000001", scan_id=self.scan, age_s=0.,
                    slam_health=dict(confidence=1.,consecutive_rejects=0), pose=dict(self.pose),
                    explorer=dict(running=False,dry_run=True,state="idle",goal=None,path=[]),
                    grid=dict(width=320,height=320,encoding="base64-uint8-x-major",resolution_m=.1,
                              origin_xy_m=[-16.,-16.],data=base64.b64encode(raw).decode(),
                              sha256=hashlib.sha256(raw).hexdigest()))
        composed = compose(self.router,self.epochs,self.placement,live,[self.door])
        self.measurements.append({"scan_id": self.scan, "pose": dict(self.pose),
                                  "doors": composed["layers"]["door_info"]})
        result = navigation_snapshot(self.router,composed)
        return result

    def provenance(self):
        files = {}
        for name in ("navigation.py", "site_route.py"):
            path = SOURCE / name if SOURCE.exists() else Path(__file__).with_name(name)
            files[name] = hashlib.sha256(path.read_bytes()).hexdigest()
        return dict(schema="wendy.doorway-benchmark.v1", robot="go2", scenario=self.config,
                    source_files=files, observation_model="synthetic occupancy with declared faults",
                    handoff_date="2026-12-03", physical_readiness=False)


def planner_trial(config, limit=40):
    fixture = Fixture(config)
    record = {**fixture.provenance(), "mode":"planner-only", "actions":[]}
    arrived = False
    try:
        plan = fixture.nav.point_plan(fixture.goal, fixture.nav.map(), max_route_m=10.)
        for _ in range(limit):
            step = fixture.nav.progress(plan["plan_id"])
            if step.get("arrived"):
                arrived = True
                break
            action = step["offered_action"]
            record["actions"].append(action)
            name, amount = action["action"], action["amount"]
            p = fixture.pose
            if name in ("rotate_left", "align_left", "rotate_right", "align_right"):
                p["yaw_rad"] += math.radians(amount) * (1 if name.endswith("left") else -1)
            else:
                angle = p["yaw_rad"] + {"forward":0,"forward_doorway":0,"backward":math.pi,
                    "left":math.pi/2,"nudge_left":math.pi/2,"right":-math.pi/2,"nudge_right":-math.pi/2}[name]
                p["x"] += amount*math.cos(angle); p["y"] += amount*math.sin(angle)
    except NavigationRefused as exc:
        record["refusal"] = str(exc)
    record.update(arrived=arrived, final_pose=fixture.pose, measurements=fixture.measurements,
                  success=arrived if config["expectation"]=="arrive" else record.get("refusal") in {"no_known_free_route", "start_clearance_not_mapped", "doorway_too_narrow", "doorway_lane_not_clear"})
    if not arrived and "refusal" not in record:
        record["reason"] = "action_budget_exhausted"
    record["status"] = "passed" if record["success"] else "failed"
    return record
