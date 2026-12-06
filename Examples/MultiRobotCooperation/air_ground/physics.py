"""One Go2 and one Crazyflie in a shared outdoor MuJoCo collision world.

There is exactly one mj_step call per step. The inspector uses the existing
Go2 ONNX walking policy and joint torques. The scout uses the existing four
rotor model/controller, reached only through the loopback MAVLink adapter.
Only reset assigns root poses. The caller serializes access to this object.
"""
from __future__ import annotations

import copy
from dataclasses import dataclass
import hashlib
import json
import math
from pathlib import Path
import sys
import time
import xml.etree.ElementTree as ET

import mujoco
import numpy as np

EXAMPLE = Path(__file__).resolve().parents[1]
if str(EXAMPLE) not in sys.path:
    sys.path.insert(0, str(EXAMPLE))
from ground import physics as ground

DRONE_SOURCE = EXAMPLE.parent / "DroneFormationMujoco"
if str(DRONE_SOURCE) not in sys.path:
    sys.path.insert(0, str(DRONE_SOURCE))
from drone_formation.choreography import PAD_HEIGHT
from drone_formation.control import quat_to_matrix
from drone_formation.mavlink import MavlinkSwarmAdapter
from drone_formation.model import CF2_XML, build_xml

TIMESTEP = ground.TIMESTEP
BOUNDS = ground.BOUNDS
TARGET = ground.TARGET
GROUND_STARTS = {"inspector": (-2., 1., 0.)}
SCOUT_START = np.array([-2., -1., PAD_HEIGHT])
CONTROL_DECIMATION = 2


def _verify_drone_assets():
    lock = DRONE_SOURCE / "assets.lock.json"
    manifest = json.loads(lock.read_text())
    for entry in manifest["files"]:
        if not entry["path"].startswith("models/"):
            continue
        path = DRONE_SOURCE / entry["path"]
        if not path.is_file() or hashlib.sha256(path.read_bytes()).hexdigest() != entry["sha256"]:
            raise ValueError(f"missing or invalid pinned Crazyflie asset {path}; run python -m drone_formation.assets")
    return {"source": manifest["sources"]["bitcraze_crazyflie_2"],
            "lock_sha256": hashlib.sha256(lock.read_bytes()).hexdigest()}


def _model(assets):
    root = ground._model_xml(assets, starts=GROUND_STARTS, walls=False)
    root.set("model", "outdoor_air_ground_cooperation")
    root.find("compiler").set("autolimits", "true")
    # Keep the Go2 policy's original Euler integration. Motor lag is still a
    # dynamic activation state, with the same 2 ms physical integration step.
    root.find("option").set("integrator", "Euler")
    world = root.find("worldbody")
    world.find("geom[@name='floor']").set("rgba", ".27 .33 .27 1")
    ET.SubElement(world, "geom", name="courtyard_path", type="box", pos="0 1 .001",
                  size="3.6 .65 .001", rgba=".55 .56 .51 1", contype="0", conaffinity="0", mass="0")
    ET.SubElement(world, "geom", name="scout_pad", type="cylinder", pos="-2 -1 .002",
                  size=".19 .002", rgba=".18 .25 .31 1", contype="0", conaffinity="0", mass="0")
    drone = ET.fromstring(build_xml(SCOUT_START[None]))
    # Go2 and Crazyflie both use class visual and material white. Namespace
    # imported classes/materials/meshes while keeping cf0 sensor/actuator names.
    classes = {element.get("class") for element in drone.iter("default") if element.get("class")}
    assets_by_type = {}
    for element in drone.find("asset"):
        name = element.get("name") or Path(element.get("file", "")).stem
        assets_by_type.setdefault(element.tag, {})[name] = "air_"+name
        element.set("name", "air_"+name)
        if element.get("file"):
            element.set("file", str((CF2_XML.parent / "assets" / element.get("file")).resolve()))
    for element in drone.iter():
        for key in ("class", "childclass"):
            if element.get(key) in classes:
                element.set(key, "air_"+element.get(key))
        for key in ("mesh", "material", "texture"):
            if element.get(key) in assets_by_type.get(key, {}):
                element.set(key, assets_by_type[key][element.get(key)])
    for default in drone.find("default"):
        root.find("default").append(copy.deepcopy(default))
    for asset in drone.find("asset"):
        root.find("asset").append(copy.deepcopy(asset))
    world.append(copy.deepcopy(drone.find("worldbody/body")))
    for actuator in drone.find("actuator"):
        root.find("actuator").append(copy.deepcopy(actuator))
    root.append(copy.deepcopy(drone.find("sensor")))
    model = mujoco.MjModel.from_xml_string(ET.tostring(root, encoding="unicode"))
    return model


@dataclass
class Scout:
    body_id: int
    root_q: int
    root_v: int
    actuators: np.ndarray
    activation: np.ndarray
    sensors: dict


class World:
    def __init__(self, asset_dir=None, *, mavlink_bind=("127.0.0.1", 14670), monotonic=time.monotonic):
        assets = Path(asset_dir) if asset_dir is not None else ground.DEFAULT_ASSETS
        drone_provenance = _verify_drone_assets()
        model = _model(assets)
        self.ground = ground.World(assets, monotonic=monotonic, model=model, starts=GROUND_STARTS)
        self.model, self.data = self.ground.model, self.ground.data
        self._clock = monotonic
        self.provenance = {"ground": self.ground.provenance, "air": drone_provenance}
        root = self.model.joint("cf0_joint").id
        actuators = np.array([self.model.actuator(f"cf0_rotor{i}").id for i in range(4)])
        sensors = {}
        for suffix, width in (("pos", 3), ("vel", 3), ("quat", 4), ("gyro", 3)):
            sensor = self.model.sensor(f"cf0_{suffix}").id
            if self.model.sensor_dim[sensor] != width:
                raise ValueError(f"Unexpected scout sensor dimension: {suffix}")
            start = int(self.model.sensor_adr[sensor])
            sensors[suffix] = slice(start, start+width)
        self.scout = Scout(self.model.body("cf0").id, int(self.model.jnt_qposadr[root]),
                           int(self.model.jnt_dofadr[root]), actuators,
                           self.model.actuator_actadr[actuators].copy(), sensors)
        if (self.model.actuator_trntype[actuators] != mujoco.mjtTrn.mjTRN_SITE).any() or (self.scout.activation < 0).any():
            raise ValueError("Scout requires four site rotor actuators with motor lag")
        self.robots = {"scout": self.scout, "inspector": self.ground.robots["inspector"]}
        self.mavlink = MavlinkSwarmAdapter(1, mavlink_bind, system_id_base=1)
        self.mavlink.boot_wall = self._clock()
        self.reference = SCOUT_START.copy()
        self._scene = None
        self.reset()

    @property
    def epoch(self):
        return self.ground.epoch

    @property
    def mode(self):
        return self.ground.mode

    def reset(self):
        self.ground.reset()
        self.mavlink.reset()
        self.reference = SCOUT_START.copy()
        self.scout_stop_requested = False
        self.robot_contact_steps = 0

    def close(self):
        self.mavlink.close()

    def command(self, robot_id, vx, vy, wz):
        if robot_id == "scout":
            raise ValueError("Scout flight commands require MAVLink UDP; direct velocity control is unavailable")
        self.ground.command(robot_id, vx, vy, wz)

    def stop(self, robot_id=None):
        """Clear ground commands; the external scout client must LAND over UDP.

        This intentionally does not disarm, teleport, or bypass the drone's
        command owner. A stopped sender also invokes the MAVLink lease fallback.
        """
        if robot_id not in (None, "scout", "inspector"):
            raise KeyError(robot_id)
        if robot_id in (None, "inspector"):
            self.ground.stop("inspector")
        if robot_id in (None, "scout"):
            self.scout_stop_requested = True

    def drone_sensors(self):
        return tuple(self.data.sensordata[self.scout.sensors[key]].copy()[None]
                     for key in ("pos", "vel", "quat", "gyro"))

    def step(self):
        self.ground.prepare_step()
        if self.ground._steps % CONTROL_DECIMATION == 0:
            position, velocity, quaternion, rates = self.drone_sensors()
            rotors, reference = self.mavlink.update(TIMESTEP*CONTROL_DECIMATION, float(self.data.time),
                position, velocity, quat_to_matrix(quaternion), rates, now=self._clock())
            self.data.ctrl[self.scout.actuators] = rotors[0]
            self.reference = reference[0]
        mujoco.mj_step(self.model, self.data)
        self.ground._steps += 1
        roots = {self.scout.body_id, self.robots["inspector"].body_id}
        for contact in self.data.contact:
            bodies = self.model.geom_bodyid[[contact.geom1, contact.geom2]]
            if set(self.model.body_rootid[bodies]) == roots:
                self.robot_contact_steps += 1
                break

    def scene(self):
        if self._scene is None:
            scene = self.ground.scene()
            scene["robot_bodies"] = {key: robot.body_id for key, robot in self.robots.items()}
            scene["robot_body"] = self.scout.body_id
            scene["environment"] = "open outdoor courtyard"
            scene["bounds"] = copy.deepcopy(BOUNDS)
            scene["target"] = copy.deepcopy(TARGET)
            scene.pop("id", None)
            scene["id"] = hashlib.sha256(ground.compact_json(scene)).hexdigest()
            self._scene = scene
        return copy.deepcopy(self._scene)

    def snapshot(self):
        state = self.ground.snapshot()
        scout, vehicle = self.scout, self.mavlink.vehicles[0]
        q, v = scout.root_q, scout.root_v
        quaternion = self.data.qpos[q+3:q+7]
        w, x, y, z = quaternion
        position = self.data.qpos[q:q+3]
        state["robots"]["scout"] = {
            "kind": "air", "body_id": scout.body_id, "position": position.tolist(),
            "quaternion_wxyz": quaternion.tolist(),
            "yaw": math.atan2(2*(w*z+x*y), 1-2*(y*y+z*z)),
            "linear_velocity_world": self.data.qvel[v:v+3].tolist(),
            "angular_velocity_body": self.data.qvel[v+3:v+6].tolist(),
            "mode": vehicle.mode, "armed": vehicle.armed,
            "landed": bool(not vehicle.armed and position[2] < .08),
            "stop_requested": self.scout_stop_requested, "system_id": vehicle.system_id,
            "rotor_thrust": self.data.act[scout.activation].tolist(),
            "target": self.reference.tolist(),
        }
        state["robots"]["inspector"]["kind"] = "ground"
        state["mavlink"] = self.mavlink.status()
        state["robot_contacts"] = self.robot_contact_steps
        return state
