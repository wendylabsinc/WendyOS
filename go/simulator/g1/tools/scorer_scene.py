"""Synthetic paired camera/LiDAR scenes for map-change localization tests.

These are static sensor-rig exposures in two authored rooms, not robot dynamics
or replicas of the office. Every exposure raycasts and renders one MuJoCo state.
The immutable reference map excludes added cans and retains the original desk.
"""

import copy
import hashlib
import math
from pathlib import Path
import sys
from types import SimpleNamespace
import xml.etree.ElementTree as ET

import mujoco
import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from g1_sim.camera import intrinsics
from g1_sim.data_capture import encode, geometry as export_geometry, host_clock, transform
from g1_sim.lidar import Lidar, RAY_COUNT

try:
    from .lidar_scorer import BEAMS
except ImportError:
    from lidar_scorer import BEAMS

WIDTH, HEIGHT = 160, 90
CAN_RADIUS, CAN_HEIGHT = .033, .122
SCENARIOS = ("baseline", "desk_5cm", "desk_15cm", "desk_30cm", "cans_1", "cans_5", "combined")
ROOMS = ("room_a", "room_b")
DESK_DIRECTION = np.array([.8, .6], dtype=np.float64)


def _values(values):
    return " ".join(str(float(v)) for v in values)


def _box(parent, name, position, half_size, color):
    return ET.SubElement(parent, "geom", name=name, type="box", pos=_values(position),
                         size=_values(half_size), rgba=_values(color), group="0")


class SceneWorld:
    bounds = ((-3., 3.), (-3., 3.))

    def __init__(self, room_id="room_a"):
        if room_id not in ROOMS:
            raise ValueError(f"unknown synthetic room: {room_id}")
        self.room_id = room_id
        self.renderer = None
        self.closed = False
        self.current_scenario = None
        self.desk_center = np.array([1.25, .75] if room_id == "room_a" else [-1.25, -.25])
        self.desk_yaw = 0. if room_id == "room_a" else math.pi/2
        self.desk_half_size = np.array([.8, .45])
        self.desk_surface_z = .76
        self.partition = None if room_id == "room_a" else ((.4, 1.9), (.08, .9))
        self.room_half_size = (4., 4.) if room_id == "room_a" else (4.5, 3.75)
        c, s = math.cos(self.desk_yaw), math.sin(self.desk_yaw)
        self.desk_rotation = np.array([[c, -s], [s, c]])
        # First three cans sit on the tabletop. The remaining two stand on
        # the floor; every cylinder has the same physical dimensions.
        self.can_offsets = np.array([[-.45, -.25], [0., .20], [.45, -.10], [1.05, -.65], [-1.05, .65]])
        self.can_supports = ("desktop", "desktop", "desktop", "floor", "floor")
        self.model = self._model()
        self.data = mujoco.MjData(self.model)
        self.rig_body = self.model.body("pelvis").id
        self.rig_mocap = self.model.body_mocapid[self.rig_body]
        self.desk_mocap = self.model.body_mocapid[self.model.body("desk").id]
        self.can_mocaps = [self.model.body_mocapid[self.model.body(f"can_{i}").id] for i in range(5)]
        self.can_geoms = [self.model.geom(f"can_{i}").id for i in range(5)]
        self.lidar_id = self.model.site("lidar").id
        self.camera_id = self.model.camera("front").id
        self.lidar = Lidar()
        self._configure("baseline")
        mujoco.mj_forward(self.model, self.data)
        self._geometry = export_geometry(self.model, self.data)
        self.map_sha256 = hashlib.sha256(encode(self._geometry)).hexdigest()

    def _model(self):
        root = ET.Element("mujoco", model=self.room_id)
        visual = ET.SubElement(root, "visual")
        ET.SubElement(visual, "global", offwidth=str(WIDTH), offheight=str(HEIGHT))
        ET.SubElement(visual, "quality", offsamples="0")
        world = ET.SubElement(root, "worldbody")
        ET.SubElement(world, "light", pos="0 0 4", diffuse=".8 .8 .8", ambient=".25 .25 .25")
        ET.SubElement(world, "geom", name="floor", type="plane", size="6 6 .1", rgba=".47 .48 .50 1", group="0")
        x, y = self.room_half_size
        _box(world, "east_wall", (x, 0, 1.5), (.1, y+.1, 1.5), (.65, .34, .28, 1))
        _box(world, "west_wall", (-x, 0, 1.5), (.1, y+.1, 1.5), (.65, .64, .60, 1))
        _box(world, "north_wall", (0, y, 1.5), (x+.1, .1, 1.5), (.48, .57, .63, 1))
        _box(world, "south_wall", (0, -y, 1.5), (x+.1, .1, 1.5), (.64, .60, .51, 1))
        if self.partition is not None:
            center, size = self.partition
            _box(world, "partition_wall", (*center, 1.2), (*size, 1.2), (.56, .57, .59, 1))
        # A low cabinet changes room B's geometry, in addition to its dimensions,
        # partition, desk position and orientation.
        if self.room_id == "room_b":
            _box(world, "cabinet", (2.4, -2.0, .55), (.45, .8, .55), (.30, .36, .34, 1))
        desk = ET.SubElement(world, "body", name="desk", mocap="true")
        _box(desk, "desktop", (0, 0, .72), (.8, .45, .04), (.46, .29, .15, 1))
        for i, (x, y) in enumerate(((-.68, -.33), (-.68, .33), (.68, -.33), (.68, .33))):
            _box(desk, f"desk_leg_{i}", (x, y, .34), (.04, .04, .34), (.24, .24, .25, 1))
        for i in range(5):
            can = ET.SubElement(world, "body", name=f"can_{i}", mocap="true", pos="0 0 -10")
            ET.SubElement(can, "geom", name=f"can_{i}", type="cylinder",
                          size=_values((CAN_RADIUS, CAN_HEIGHT/2)), group="5",
                          rgba=".72 .13 .10 1", mass=".36")
        rig = ET.SubElement(world, "body", name="pelvis", mocap="true", pos="0 0 1")
        ET.SubElement(rig, "site", name="lidar", pos=".1 0 .1", group="4")
        ET.SubElement(rig, "camera", name="front", pos=".15 0 .2", xyaxes="0 -1 0 0 0 1", fovy="60")
        return mujoco.MjModel.from_xml_string(ET.tostring(root, encoding="unicode"))

    def geometry(self):
        """Return an owned copy of the clean known map, never the perturbed map."""
        return copy.deepcopy(self._geometry)

    def valid_pose(self, xy):
        xy = np.asarray(xy, dtype=float)
        if xy.shape != (2,) or not np.isfinite(xy).all():
            return False
        if not all(lo <= value <= hi for value, (lo, hi) in zip(xy, self.bounds)):
            return False
        # Conservative union across desk shifts keeps paired poses valid.
        for distance in (0., .05, .15, .30):
            center = self.desk_center + DESK_DIRECTION*distance
            relative = self.desk_rotation.T @ (xy-center)
            if (np.abs(relative) < self.desk_half_size + .25).all():
                return False
            for offset, support in zip(self.can_offsets, self.can_supports):
                if support == "floor" and np.linalg.norm(xy-(center+self.desk_rotation@offset)) < .20:
                    return False
        if self.partition is not None:
            center, size = self.partition
            if (np.abs(xy-np.array(center)) < np.array(size)+.25).all():
                return False
        if self.room_id == "room_b" and (np.abs(xy-[2.4, -2.0]) < np.array([.45, .8])+.25).all():
            return False
        return True

    def _configure(self, scenario):
        if scenario not in SCENARIOS:
            raise ValueError(f"unknown scene scenario: {scenario}")
        distance = {"desk_5cm": .05, "desk_15cm": .15, "desk_30cm": .30, "combined": .15}.get(scenario, 0.)
        count = {"cans_1": 1, "cans_5": 5, "combined": 5}.get(scenario, 0)
        delta = DESK_DIRECTION*distance
        center = self.desk_center + delta
        self.data.mocap_pos[self.desk_mocap] = [*center, 0.]
        self.data.mocap_quat[self.desk_mocap] = [math.cos(self.desk_yaw/2), 0., 0., math.sin(self.desk_yaw/2)]
        cans = []
        for i, (mocap, geom, offset, support) in enumerate(zip(self.can_mocaps, self.can_geoms, self.can_offsets, self.can_supports)):
            active = i < count
            self.model.geom_group[geom] = 0 if active else 5
            xy = center + self.desk_rotation@offset
            z = self.desk_surface_z + CAN_HEIGHT/2 if support == "desktop" else CAN_HEIGHT/2
            self.data.mocap_pos[mocap] = [*xy, z] if active else [0., 0., -10.]
            self.data.mocap_quat[mocap] = [1., 0., 0., 0.]
            if active:
                cans.append({"name": f"can_{i}", "position_m": [*map(float, xy), z], "support": support,
                             "radius_m": CAN_RADIUS, "height_m": CAN_HEIGHT})
        # Lidar owns a copied ray model; refresh its group mask on scenario changes.
        if scenario != self.current_scenario:
            self.lidar = Lidar()
        self.current_scenario = scenario
        return {"scenario": scenario, "desk_translation_m": [*map(float, delta), 0.],
                "desk_translation_distance_m": distance, "desk_yaw_change_rad": 0.,
                "can_count": count, "cans": cans}

    def capture(self, pose, scenario="baseline", simulation_ns=0):
        if self.closed:
            raise RuntimeError("scene capture is closed")
        pose = np.asarray(pose, dtype=np.float64)
        if pose.shape != (3,) or not np.isfinite(pose).all() or not self.valid_pose(pose[:2]):
            raise ValueError("pose must be finite x/y/yaw in the shared valid capture region")
        if type(simulation_ns) is not int or simulation_ns < 0:
            raise ValueError("simulation_ns must be a nonnegative integer")
        perturbation = self._configure(scenario)
        self.data.mocap_pos[self.rig_mocap] = [*pose[:2], 1.]
        self.data.mocap_quat[self.rig_mocap] = [math.cos(pose[2]/2), 0., 0., math.sin(pose[2]/2)]
        self.data.time = simulation_ns / 1e9
        mujoco.mj_forward(self.model, self.data)
        acquired = host_clock()
        sampler = SimpleNamespace(model=self.model, data=self.data, lidar_id=self.lidar_id,
                                  epoch=0, wall_timestamp_ns=acquired["unix_ns"],
                                  geom_group=np.array([1, 0, 0, 0, 0, 0], dtype=np.uint8))
        cloud = self.lidar.sample(sampler)
        full_ranges = np.zeros(RAY_COUNT, dtype=np.float32)
        full_ranges[cloud["ray_indices"]] = np.linalg.norm(cloud["xyz"], axis=1)
        can_hits = np.isin(self.lidar.geom_id[cloud["ray_indices"]], self.can_geoms).sum()
        selected_can_hits = (np.isin(self.lidar.geom_id[BEAMS], self.can_geoms) & (full_ranges[BEAMS] > 0)).sum()
        if self.renderer is None:
            self.renderer = mujoco.Renderer(self.model, height=HEIGHT, width=WIDTH)
        self.renderer.update_scene(self.data, camera=self.camera_id)
        rgb = self.renderer.render().copy()
        current_geometry = export_geometry(self.model, self.data)
        body_rotation = self.data.xmat[self.rig_body].reshape(3, 3)
        body_position = self.data.xpos[self.rig_body]
        lidar_rotation = self.data.site_xmat[self.lidar_id].reshape(3, 3)
        optical_rotation = self.data.cam_xmat[self.camera_id].reshape(3, 3) @ np.diag([1., -1., -1.])
        calibration = {
            "camera": {"width": WIDTH, "height": HEIGHT, "intrinsics_fx_fy_cx_cy": list(intrinsics(WIDTH, HEIGHT, 60.)),
                       "distortion": [0., 0., 0., 0., 0.], "frame": "camera_optical_frame"},
            "body_from_lidar": transform(body_rotation.T @ (self.data.site_xpos[self.lidar_id]-body_position), body_rotation.T@lidar_rotation),
            "body_from_camera_optical": transform(body_rotation.T @ (self.data.cam_xpos[self.camera_id]-body_position), body_rotation.T@optical_rotation),
        }
        return {
            "room_id": self.room_id, "scenario": scenario, "map_sha256": self.map_sha256,
            "ranges": full_ranges[BEAMS].copy(), "full_ranges": full_ranges,
            "full_xyz": cloud["xyz"].copy(), "ray_indices": cloud["ray_indices"].copy(),
            "rgb": rgb, "pose_xy_yaw": pose.copy(), "simulation_ns": simulation_ns,
            "camera_simulation_ns": simulation_ns, "lidar_simulation_ns": simulation_ns,
            "host_clock": acquired, "calibration": calibration,
            "world_geometry": current_geometry, "world_sha256": hashlib.sha256(encode(current_geometry)).hexdigest(),
            "perturbation": perturbation, "can_hit_count": int(can_hits),
            "selected_can_hit_count": int(selected_can_hits),
            "world_from_body": transform(body_position, body_rotation),
            "world_from_lidar": transform(self.data.site_xpos[self.lidar_id], lidar_rotation),
            "world_from_camera_optical": transform(self.data.cam_xpos[self.camera_id], optical_rotation),
            "sensor_model": "instantaneous ideal five-ring LiDAR and global-shutter pinhole; static posed rig, no robot dynamics",
        }

    def close(self):
        if not self.closed:
            self.closed = True
            if self.renderer is not None:
                self.renderer.close()

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self.close()
