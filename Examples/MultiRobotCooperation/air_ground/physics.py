"""One Go2 and one Crazyflie in a shared outdoor MuJoCo collision world.

There is exactly one mj_step call per step. The inspector uses the existing
Go2 ONNX walking policy and joint torques. The scout uses the existing four
rotor model/controller, reached only through the loopback MAVLink adapter.
Only reset assigns root poses. The caller serializes access to this object.
"""
from __future__ import annotations

import copy
from collections import deque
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
from drone_formation.mavlink import MavlinkSwarmAdapter, attitude_ned, enu_to_ned
from drone_formation.model import CF2_XML, build_xml

TIMESTEP = ground.TIMESTEP
BOUNDS = ground.BOUNDS
TARGET = ground.TARGET
GROUND_STARTS = {"inspector": (-2., 1., 0.)}
SCOUT_START = np.array([-2., -1., PAD_HEIGHT])
CONTROL_DECIMATION = 2

# Surveyed structures are separate from movable objects and scene truth. These
# unequal boxes leave the courtyard open while providing observable scan shape.
LANDMARKS = [
    {"name": "north_bench", "position": [-1.4, 2.65, .65], "half_size": [1.05, .13, .65], "yaw": .08},
    {"name": "west_pillar", "position": [-3.45, -.7, .65], "half_size": [.21, .53, .65], "yaw": -.13},
    {"name": "east_cabinet", "position": [3.4, -1.65, .7], "half_size": [.30, .65, .7], "yaw": .25},
    {"name": "north_east_pillar", "position": [2.4, 2.6, .65], "half_size": [.43, .22, .65], "yaw": -.25},
    {"name": "south_bench", "position": [-.3, -2.6, .6], "half_size": [.72, .16, .6], "yaw": .18},
]
SENSOR_NOISE = {"lidar_sigma_m": .012, "lidar_bias_m": .006, "lidar_dropout": .02,
                "gnss_sigma_m": [.025, .025, .012], "gnss_bias_m": [.012, -.008, .004],
                "imu_sigma_rad": .004, "imu_bias_rad": .002,
                "height_sigma_m": .004, "message_delay_s": .04}


def random_scene(seed):
    """Deterministic simulator inputs; never pass this manifest to estimators."""
    rng = np.random.default_rng(int(seed))
    noise = copy.deepcopy(SENSOR_NOISE)
    noise.update(lidar_bias_m=float(rng.uniform(-.015, .015)),
                 gnss_bias_m=rng.uniform(-.02, .02, 3).tolist(),
                 imu_bias_rad=float(rng.uniform(-.004, .004)),
                 message_delay_s=float(rng.uniform(.02, .08)))
    return {"seed": int(seed), "target_position": [float(rng.uniform(1.3, 2.6)), float(rng.uniform(.6, 1.4)), .25],
            "landmarks": copy.deepcopy(LANDMARKS), "sensor_noise": noise,
            "clutter": [{"name": "red_distractor", "position": [float(rng.uniform(-.5, .5)), -.35, .22],
                         "half_size": [.13, .13, .22], "yaw": float(rng.uniform(-.5, .5)), "rgba": [.85, .08, .06, 1.]},
                        {"name": "movable_crate", "position": [float(rng.uniform(.4, 1.8)), 2., .32],
                         "half_size": [.18, .24, .32], "yaw": float(rng.uniform(-.5, .5)), "rgba": [.48, .34, .18, 1.]}],
            "occluders": [{"name": "occluder", "position": [float(rng.uniform(.5, 1.3)), -2., .7],
                           "half_size": [.28, .2, .7], "yaw": 0., "rgba": [.34, .4, .45, 1.]}]}


def _quat_product(a, b):
    w, x, y, z = a
    v, i, j, k = b
    return np.array([w*v-x*i-y*j-z*k, w*i+x*v+y*k-z*j,
                     w*j-x*k+y*v+z*i, w*k+x*j-y*i+z*v])


class _MeasuredTelemetry(MavlinkSwarmAdapter):
    """The generic autopilot retains internal rotor feedback; tasks see sensors."""
    def __init__(self, source, *args, **kwargs):
        self.source = source
        self.pending = deque(maxlen=128)
        self.latest = None
        self.next_sample = 0.
        super().__init__(*args, **kwargs)

    def reset(self):
        super().reset()
        self.pending.clear()
        self.latest, self.next_sample = None, 0.

    def _telemetry(self, index, now, position, velocity, rotation, rates):
        simulation_ns = round(self.source.data.time*1e9)
        if self.source.data.time >= self.next_sample:
            packet = self.source.drone_estimate()
            packet['_acquired_monotonic'] = now
            self.pending.append(packet)
            self.next_sample = self.source.data.time+.02
        while self.pending and self.pending[0]['release_simulation_ns'] <= simulation_ns:
            self.latest = self.pending.popleft()
        if self.latest is None:
            return
        sample = self.latest
        measured_position = np.asarray(sample['position'])
        measured_velocity = np.asarray(sample['linear_velocity_world'])
        measured_rotation = quat_to_matrix(np.array(sample['quaternion_wxyz'])[None])[0]
        measured_rates = np.asarray(sample['angular_velocity_body'])
        vehicle, encoder = self.vehicles[index], self.encoders[index]
        # Preserve acquisition boot time despite delivery delay. Heartbeat uses
        # current monotonic time and the base implementation's authority state.
        previous = vehicle.last_telemetry
        vehicle.last_telemetry = now
        super()._telemetry(index, now, measured_position, measured_velocity, measured_rotation, measured_rates)
        vehicle.last_telemetry = previous
        if vehicle.peer is not None and now-previous >= .05:
            stamp = max(0, round((sample['_acquired_monotonic']-self.boot_wall)*1000)) % 2**32
            encoder.local_position_ned_send(stamp, *enu_to_ned(measured_position), *enu_to_ned(measured_velocity))
            angles, body_rates = attitude_ned(measured_rotation, measured_rates)
            encoder.attitude_send(stamp, *angles, *body_rates)
            vehicle.last_telemetry = now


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


def _model(assets, configuration=None):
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
    if configuration is not None:
        target = configuration['target_position']
        world.find("geom[@name='red_target']").set('pos', ' '.join(map(str, target)))
        for name, offset, size in (
            ('top', [0., 0., .251], [.06, .06, .001]),
            ('east', [.151, 0., 0.], [.001, .06, .06]),
            ('west', [-.151, 0., 0.], [.001, .06, .06]),
            ('north', [0., .151, 0.], [.06, .001, .06]),
            ('south', [0., -.151, 0.], [.06, .001, .06])):
            ET.SubElement(world, 'geom', name='marker_'+name, type='box',
                pos=' '.join(map(str, np.asarray(target)+offset)), size=' '.join(map(str, size)),
                rgba='.95 .95 .95 1', contype='0', conaffinity='0', mass='0')
        if not configuration.get('target_present', True):
            for geometry in list(world.findall('geom')):
                if geometry.get('name') == 'red_target' or geometry.get('name', '').startswith('marker_'):
                    world.remove(geometry)
        for kind in ('landmarks', 'clutter', 'occluders'):
            for box in configuration.get(kind, []):
                ET.SubElement(world, 'geom', name=box['name'], type='box',
                    pos=' '.join(map(str, box['position'])), size=' '.join(map(str, box['half_size'])),
                    euler=f"0 0 {box.get('yaw', 0.)}",
                    rgba=' '.join(map(str, box.get('rgba', [.30, .37, .44, 1.]))))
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
    def __init__(self, asset_dir=None, *, mavlink_bind=("127.0.0.1", 14670), monotonic=time.monotonic,
                 scene_config=None, sensor_mode=False):
        assets = Path(asset_dir) if asset_dir is not None else ground.DEFAULT_ASSETS
        self.sensor_mode = bool(sensor_mode)
        self.scene_config = copy.deepcopy(scene_config) if scene_config is not None else {
            'seed': 0, 'target_position': TARGET['position'], 'landmarks': LANDMARKS,
            'clutter': [], 'occluders': [], 'sensor_noise': SENSOR_NOISE}
        self.scene_config = copy.deepcopy(self.scene_config)
        self.noise = {**copy.deepcopy(SENSOR_NOISE), **self.scene_config.get('sensor_noise', {})}
        self.scene_config['sensor_noise'] = self.noise
        self.scene_config.setdefault('landmarks', copy.deepcopy(LANDMARKS))
        self.scene_config.setdefault('target_position', copy.deepcopy(TARGET['position']))
        target = np.asarray(self.scene_config['target_position'], dtype=float)
        if target.shape != (3,) or not np.isfinite(target).all() or abs(target[0]) > 3.2 or abs(target[1]) > 2.2 or target[2] != .25:
            raise ValueError('target must be a finite grounded beacon within the courtyard')
        if not 0 <= self.noise['message_delay_s'] <= .5 or not 0 <= self.noise['lidar_dropout'] <= 1:
            raise ValueError('invalid sensor delay or dropout')
        drone_provenance = _verify_drone_assets()
        model = _model(assets, self.scene_config if sensor_mode or scene_config is not None else None)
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
        self.mavlink = (_MeasuredTelemetry(self, 1, mavlink_bind, system_id_base=1) if self.sensor_mode
                        else MavlinkSwarmAdapter(1, mavlink_bind, system_id_base=1))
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
        seed = int(self.scene_config.get('seed', 0))
        self._lidar_rng = np.random.default_rng(np.random.SeedSequence([seed, self.epoch, 1]))
        self._pose_rng = np.random.default_rng(np.random.SeedSequence([seed, self.epoch, 2]))
        self._drone_packet = None
        self._lidar_packet = None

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

    def blueprint(self):
        """Surveyed geometry only. No target, clutter, seed, or current pose."""
        value = {'schema': 'wendy.courtyard.blueprint.v1', 'frame': 'courtyard ENU floor origin',
                 'bounds': {'x': [-3.1, 3.1], 'y': [-2.25, 2.25]},
                 'objects': copy.deepcopy(self.scene_config['landmarks'])}
        value['id'] = hashlib.sha256(ground.compact_json(value)).hexdigest()
        return value

    def _stamp(self):
        stamp = round(self.data.time*1e9)
        return {'epoch': self.epoch, 'simulation_ns': stamp,
                'release_simulation_ns': stamp+round(self.noise['message_delay_s']*1e9)}

    def drone_estimate(self):
        """Synthetic GNSS/IMU acquisition. Truth is used only to generate sensors.

        Position and orientation covariance order is ENU x/y/z followed by
        small rotations about world ENU axes. Acquisition and delivery clocks
        are distinct; consumers must retain this stamp when delaying a packet.
        """
        stamp = self._stamp()
        if self._drone_packet is not None and self._drone_packet['simulation_ns'] == stamp['simulation_ns']:
            return copy.deepcopy(self._drone_packet)
        position, velocity, quaternion, rates = self.drone_sensors()
        rng = self._pose_rng
        sigma = np.asarray(self.noise['gnss_sigma_m'])
        orientation_sigma = self.noise['imu_sigma_rad']
        rotation_noise = rng.normal(0., orientation_sigma, 3)+[0., 0., self.noise['imu_bias_rad']]
        angle = np.linalg.norm(rotation_noise)
        delta = np.r_[math.cos(angle/2), rotation_noise/max(angle, 1e-12)*math.sin(angle/2)]
        measured_quaternion = _quat_product(delta, quaternion[0])
        covariance = np.diag(np.r_[sigma**2+.02**2, np.repeat(orientation_sigma**2+.004**2, 3)])
        self._drone_packet = {**stamp, 'valid': True, 'source': 'simulated noisy GNSS and IMU',
            'position': (position[0]+self.noise['gnss_bias_m']+rng.normal(0., sigma)).tolist(),
            'quaternion_wxyz': measured_quaternion.tolist(), 'covariance': covariance.tolist(),
            'covariance_order': ['x', 'y', 'z', 'rx', 'ry', 'rz'],
            'linear_velocity_world': (velocity[0]+rng.normal(0., .015, 3)).tolist(),
            'angular_velocity_body': (rates[0]+rng.normal(0., .01, 3)).tolist()}
        return copy.deepcopy(self._drone_packet)

    def lidar_capture(self, robot_id='inspector'):
        """Generate a 360-beam gravity-level scan, with no pose or object labels.

        The synthetic head uses gravity compensation, a 0.20 m forward/0.10 m
        high calibrated mount, and a 12 m maximum range. Scene truth is confined
        to ray generation and the separate noisy IMU/downward range sensors.
        """
        if robot_id != 'inspector':
            raise ValueError('the planar LiDAR is mounted on the inspector')
        stamp = self._stamp()
        if self._lidar_packet is not None and self._lidar_packet['simulation_ns'] == stamp['simulation_ns']:
            return copy.deepcopy(self._lidar_packet)
        robot = self.robots[robot_id]
        q = robot.root_q
        position = self.data.qpos[q:q+3].copy()
        quaternion = self.data.qpos[q+3:q+7]
        w, x, y, z = quaternion
        yaw = math.atan2(2*(w*z+x*y), 1-2*(y*y+z*z))
        roll = math.atan2(2*(w*x+y*z), 1-2*(x*x+y*y))
        pitch = math.asin(float(np.clip(2*(w*y-z*x), -1., 1.)))
        angles = np.linspace(-np.pi, np.pi, 360, endpoint=False)
        offset = np.array([.20, 0., .10])
        origin = position+[math.cos(yaw)*offset[0], math.sin(yaw)*offset[0], offset[2]]
        ranges, beam_status = [], []
        geom_id = np.zeros(1, dtype=np.int32)
        rng = self._lidar_rng
        for angle in angles+yaw:
            direction = np.array([math.cos(angle), math.sin(angle), 0.])
            hit = mujoco.mj_ray(self.model, self.data, origin, direction, None, 1, robot.body_id, geom_id)
            measured = hit+self.noise['lidar_bias_m']+rng.normal(0., self.noise['lidar_sigma_m'])
            if rng.random() < self.noise['lidar_dropout']:
                ranges.append(None);beam_status.append('dropout')
            elif hit < 0. or hit >= 12. or measured >= 12.:
                ranges.append(12.);beam_status.append('clear_to_max_range')
            elif measured <= .15 or not math.isfinite(measured):
                ranges.append(None);beam_status.append('invalid')
            else:
                ranges.append(float(measured));beam_status.append('hit')
        imu = np.array([roll, pitch, yaw])+rng.normal(0., self.noise['imu_sigma_rad'], 3)+[0., 0., self.noise['imu_bias_rad']]
        self._lidar_packet = {**stamp, 'robot': robot_id, 'frame': 'gravity-level body XY',
            'angles_rad': angles.tolist(), 'ranges_m': ranges, 'beam_status': beam_status,
            'min_range_m': .15, 'max_range_m': 12.,
            'sensor_offset_body_m': offset.tolist(),
            'noise': {'range_sigma_m': self.noise['lidar_sigma_m'], 'bias_bound_m': .02,
                      'dropout_probability': self.noise['lidar_dropout']},
            'imu': {'rpy_rad': imu.tolist(), 'covariance': (np.eye(3)*(self.noise['imu_sigma_rad']**2+.004**2)).tolist(),
                    'simulation_ns': stamp['simulation_ns'], 'epoch': self.epoch},
            'body_height_m': float(position[2]+rng.normal(0., self.noise['height_sigma_m'])),
            'body_height_variance_m2': self.noise['height_sigma_m']**2,
            'height_source': 'simulated downward floor range'}
        return copy.deepcopy(self._lidar_packet)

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
            scene["target"] = {**copy.deepcopy(TARGET), 'position': copy.deepcopy(self.scene_config['target_position'])}
            scene['sensor_mode'] = self.sensor_mode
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
        state['sensor_mode'] = self.sensor_mode
        return state
