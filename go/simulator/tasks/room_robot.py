"""A floating G1 with Dex3 hands and independent free bodies in the Wendy site."""

import math
import xml.etree.ElementTree as ET
from pathlib import Path

import mujoco
import numpy as np
from g1_sim.project import append_environment
from g1_sim.sensors import CAMERA_POSITION, IMU_POSITION, LIDAR_POSITION
from g1_sim.simulation import DEFAULT_ASSETS, JOINT_NAMES, Simulation

MAX_ITEMS = 24
REFERENCE_CAN = np.array([0.43, -0.21, 0.80])
MJLAB_MOTOR_SOURCE = (
    "https://github.com/unitreerobotics/unitree_rl_mjlab/blob/"
    "867434c6092953e26945fb099616b15be455941a/"
    "src/assets/robots/unitree_g1/g1_constants.py"
)


def mjlab_motor_armature(names):
    """Unitree rotor inertias reflected through the pinned gearbox ratios."""
    def reflected(inertias, ratios):
        return (inertias[0] * (ratios[0] * ratios[1]) ** 2
                + inertias[1] * ratios[1] ** 2 + inertias[2])

    small = reflected((.139e-4, .017e-4, .169e-4), (1 + 46 / 18, 1 + 56 / 16))
    hip = reflected((.489e-4, .098e-4, .533e-4), (4.5, 1 + 48 / 22))
    knee = reflected((.489e-4, .109e-4, .738e-4), (4.5, 5))
    wrist = reflected((.068e-4, 0, 0), (5, 5))
    result = []
    for name in names:
        if "hip_roll" in name or "knee" in name:
            value = knee
        elif "hip_pitch" in name or "hip_yaw" in name or name == "waist_yaw_joint":
            value = hip
        elif "ankle" in name or name in ("waist_roll_joint", "waist_pitch_joint"):
            value = 2 * small  # Two motors drive each parallel linkage.
        elif "wrist_pitch" in name or "wrist_yaw" in name:
            value = wrist
        else:
            value = small
        result.append(value)
    return np.asarray(result)


def build_model(manifest, directory):
    root = ET.parse(directory / "g1_with_hands.xml").getroot()
    root.find("compiler").set("meshdir", str((directory / "assets").resolve()))
    root.remove(root.find("keyframe"))
    option = root.find("option")
    option.set("timestep", ".001")
    option.set("cone", "elliptic")
    option.set("noslip_iterations", "3")
    joints = {j.get("name"): j for j in root.iter("joint") if j.get("name")}
    for actuator in root.find("actuator"):
        actuator.tag = "motor"
        actuator.attrib.pop("class", None)
        actuator.set("ctrlrange", joints[actuator.get("joint")].get("actuatorfrcrange"))
    world = root.find("worldbody")
    ET.SubElement(
        world, "geom", name="floor", type="plane", size="8 8 .1", rgba=".36 .42 .44 1"
    )
    pelvis = world.find("body[@name='pelvis']")
    # A finite soft finger pad resists twist about its contact normal.
    for link in pelvis.iter("body"):
        name = link.get("name", "")
        if "_hand_" in name or name.endswith("wrist_yaw_link"):
            for pad in link.findall("geom[@class='collision']"):
                pad.attrib.update(condim="4", priority="2", friction="1.05 .006 .0001")
    for name, pos in (("imu", IMU_POSITION), ("lidar", LIDAR_POSITION)):
        ET.SubElement(pelvis, "site", name=name, pos=" ".join(map(str, pos)), group="4")
    ET.SubElement(
        pelvis,
        "camera",
        name="front",
        pos=" ".join(map(str, CAMERA_POSITION)),
        xyaxes="0 -1 0 0 0 1",
        fovy="60",
    )
    for tag, name in (("gyro", "imu_gyro"), ("accelerometer", "imu_acceleration")):
        ET.SubElement(root.find("sensor"), tag, name=name, site="imu")
    append_environment(root, (manifest, {}))
    for slot in range(MAX_ITEMS):
        b = ET.SubElement(
            world, "body", name=f"loose_{slot}", gravcomp="1", pos=f"{slot * 0.10} 0 -2"
        )
        ET.SubElement(b, "freejoint", name=f"can_free_{slot}")
        ET.SubElement(
            b,
            "geom",
            name=f"can_{slot}",
            type="cylinder",
            size=".033 .061",
            mass=".361",
            friction=".875 .03 .002",
            rgba=".78 .035 .025 1",
        )
        ET.SubElement(
            b,
            "geom",
            name=f"lid_{slot}",
            type="cylinder",
            size=".031 .0008",
            pos="0 0 .061",
            mass="0",
            contype="0",
            conaffinity="0",
            rgba=".85 .84 .81 1",
        )
    return mujoco.MjModel.from_xml_string(ET.tostring(root, encoding="unicode"))


class RoomRobot(Simulation):
    def __init__(
        self,
        manifest,
        directory=Path("dex3-robot"),
        assets=DEFAULT_ASSETS,
        rollout=Path("rollout.npz"),
        **kwargs,
    ):
        # The stock controller validates the Wendy motor ABI and loads the gait policy.
        super().__init__(assets, **kwargs)
        self._stock_policy = self.policy
        self._mjlab_policy = None
        self.locomotion_profile = "stock"
        self.model = m = build_model(manifest, directory)
        self.data = mujoco.MjData(m)
        self.body_id = m.body("pelvis").id
        self.imu_id = m.site("imu").id
        self.gyro = self.data.sensor("imu_gyro").data
        self.joint_names = JOINT_NAMES.copy()
        ids = [m.joint(n).id for n in self.joint_names]
        motors = m.actuator_trnid[:, 0].tolist()
        self.actuators = np.array([motors.index(j) for j in ids])
        self.torque_ranges = m.actuator_ctrlrange[self.actuators]
        self.qaddr, self.vaddr = m.jnt_qposadr[ids], m.jnt_dofadr[ids]
        self._stock_armature = m.dof_armature.copy()
        self.joint_ranges = m.jnt_range[ids]
        self.fingers = [m.joint(j).name for j in motors if "_hand_" in m.joint(j).name]
        self.hand_ids = np.array([m.joint(n).id for n in self.fingers])
        self.hand_motors = np.array([motors.index(j) for j in self.hand_ids])
        self.hand_q = m.jnt_qposadr[self.hand_ids]
        self.hand_v = m.jnt_dofadr[self.hand_ids]
        self.right_names = self.joint_names[22:] + [
            n for n in self.fingers if n.startswith("right_")
        ]
        self.finger_target = np.zeros(len(self.fingers))
        with np.load(rollout, allow_pickle=False) as archive:
            names = archive["joint_names"].tolist()
            commands = archive["trace"][:, 87:][
                :, [names.index(n) for n in self.right_names]
            ]
            frames = np.minimum(np.arange(1180) * 0.8 + 275, 1160)
            self.reference = commands[(frames / 2399 * (len(commands) - 1)).astype(int)]
        self.reference_data = mujoco.MjData(m)
        self.reach = None
        self.decimation = round(self.policy.period / m.opt.timestep)
        self.epoch = 0
        self.reset()

    def reset(self):
        if hasattr(self, "_stock_policy"):
            self.policy = self._stock_policy
            self.locomotion_profile = "stock"
        if hasattr(self, "_stock_armature"):
            self.model.dof_armature[:] = self._stock_armature
        super().reset()
        if hasattr(self, "fingers"):
            self.approach = None
            self.item_ids = {}
            self.reach = self.hold_target = None
            self.finger_target[:] = 0
            for slot in range(MAX_ITEMS):
                self.activate(slot, False)
            mujoco.mj_forward(self.model, self.data)

    def arm(self, mode="sport"):
        token = super().arm(mode)
        self.hold_target = None
        self.finger_target[:] = 0
        return token

    def set_locomotion_profile(self, name, directory=Path("mjlab-policy")):
        """Select a pinned controller only at an unowned episode reset."""
        if self.owner is not None or self.data.time != 0 or self.mode != "standing":
            raise ValueError("Select the locomotion profile immediately after reset")
        if name == "stock":
            policy = self._stock_policy
        elif name == "unitree-mjlab-29dof":
            if self._mjlab_policy is None:
                from mjlab_policy import MJLabPolicy

                self._mjlab_policy = MJLabPolicy(directory)
            policy = self._mjlab_policy
        else:
            raise ValueError("Unknown locomotion profile")
        self.policy = policy
        self.locomotion_profile = name
        self.model.dof_armature[:] = self._stock_armature
        if name == "unitree-mjlab-29dof":
            self.model.dof_armature[self.vaddr] = mjlab_motor_armature(self.joint_names)
        self.policy.reset()
        self.target = self.policy.default.copy()
        self.data.qpos[self.qaddr] = self.policy.default
        self.decimation = round(self.policy.period / self.model.opt.timestep)
        self._force_policy_update = True
        mujoco.mj_forward(self.model, self.data)

    def command_velocity(self, vx, vy, wz, token=None, *, expires_at=None):
        if self.locomotion_profile == "stock":
            return super().command_velocity(vx, vy, wz, token, expires_at=expires_at)
        self._require_owner(token)
        self._require_sport()
        if self.mode not in {"standing", "moving"}:
            raise ValueError(f"cannot move a {self.mode} robot")
        if any(isinstance(v, (bool, np.bool_)) or not isinstance(
            v, (int, float, np.integer, np.floating)
        ) for v in (vx, vy, wz)):
            raise ValueError("velocity must contain three finite numbers")
        command = np.asarray([vx, vy, wz], dtype=np.float64)
        # The pinned MJLab deploy contract supports yaw in [-1, 1]. Keep the
        # room's existing translation bounds, which are narrower than training.
        low, high = np.array([-.5, -.3, -1.]), np.array([1., .3, 1.])
        if not np.isfinite(command).all() or np.any(command < low) or np.any(command > high):
            raise ValueError(f"velocity requires {low.tolist()} <= [vx, vy, wz] <= {high.tolist()}")
        self._set_velocity_command(command, expires_at)

    def snapshot(self):
        state = super().snapshot()
        state["locomotion_profile"] = self.locomotion_profile
        if self.locomotion_profile != "stock":
            state["locomotion_source"] = self.locomotion_provenance()
        return state

    def locomotion_provenance(self):
        if self.locomotion_profile == "stock":
            return {"profile": "stock"}
        return {
            **self.policy.provenance(),
            "motor_dynamics": {
                "source": MJLAB_MOTOR_SOURCE,
                "armature_kg_m2": dict(zip(
                    self.joint_names, self.model.dof_armature[self.vaddr].tolist()
                )),
                "joint_frictionloss": "Pinned Menagerie model unchanged",
            },
        }

    def activate(self, slot, active):
        m = self.model
        geom = m.geom(f"can_{slot}").id
        body = m.body(f"loose_{slot}").id
        m.geom_contype[geom] = m.geom_conaffinity[geom] = int(active)
        m.body_contype[body] = m.body_conaffinity[body] = int(active)
        m.body_gravcomp[body] = 0 if active else 1

    def place_can(self, slot, xyz):
        m, d = self.model, self.data
        j = m.joint(f"can_free_{slot}").id
        q, v = m.jnt_qposadr[j], m.jnt_dofadr[j]
        self.activate(slot, True)
        d.qpos[q : q + 7] = [*xyz, 1, 0, 0, 0]
        d.qvel[v : v + 6] = 0
        mujoco.mj_forward(m, d)

    def begin_reach(self, slot, token, external=False):
        self._require_owner(token)
        m, d = self.model, self.data
        body = m.body(f"loose_{slot}").id
        self.reach = {
            "token": token,
            "body": body,
            "geom": m.geom(f"can_{slot}").id,
            "start": d.time,
            "initial": d.xpos[body].copy(),
            "held": 0.0,
            "longest": 0.0,
            "peak": 0.0,
            "external": external,
            "steady_target": None,
            "servo_offset": np.zeros(7),
            "external_time": None,
            "external_target": None,
            "frame": -1,
            "target": None,
            "initial_arm": np.r_[d.qpos[self.qaddr[22:]], d.qpos[self.hand_q[7:]]],
        }
        self.stop(token)

    def retarget(self, angles):
        # Preserve the recorded wrist orientation while translating its trajectory
        # from the calibrated can to the selected can in room coordinates.
        m, d, fk = self.model, self.data, self.reference_data
        fk.qpos[:] = d.qpos
        fk.qpos[:7] = [0, 0, 0.793, 1, 0, 0, 0]
        fk.qpos[self.qaddr] = self.policy.default
        fk.qpos[self.qaddr[22:]] = angles[:7]
        mujoco.mj_kinematics(m, fk)
        wrist = m.body("right_wrist_yaw_link").id
        yaw = self.yaw()
        c, s = math.cos(yaw), math.sin(yaw)
        rot = np.array([[c, -s, 0], [s, c, 0], [0, 0, 1]])
        desired = self.reach["initial"] + rot @ (fk.xpos[wrist] - REFERENCE_CAN)
        desired_rot = rot @ fk.xmat[wrist].reshape(3, 3)
        fk.qpos[:7] = d.qpos[:7]
        fk.qpos[self.qaddr[:22]] = d.qpos[self.qaddr[:22]]
        qa, va = self.qaddr[22:], self.vaddr[22:]
        jp, jr = np.empty((3, m.nv)), np.empty((3, m.nv))
        for _ in range(12):
            mujoco.mj_kinematics(m, fk)
            mujoco.mj_comPos(m, fk)
            err = desired - fk.xpos[wrist]
            R = fk.xmat[wrist].reshape(3, 3)
            angular = 0.5 * np.cross(R.T, desired_rot.T).sum(axis=0)
            residual = np.r_[err, 0.20 * angular]
            if np.linalg.norm(residual) < 0.0008:
                break
            mujoco.mj_jacBody(m, fk, jp, jr, wrist)
            J = np.vstack([jp[:, va], 0.20 * jr[:, va]])
            delta = J.T @ np.linalg.solve(J @ J.T + 0.0002 * np.eye(6), residual)
            fk.qpos[qa] = np.clip(
                fk.qpos[qa] + np.clip(delta, -0.18, 0.18), *self.joint_ranges[22:].T
            )
        arm = fk.qpos[qa].copy()
        frame = self.reach["frame"]
        if 400 <= frame:
            # Close around the barrel. Guide the measured wrist from above the
            # tabletop, then raise it vertically with the fingers still closed.
            approach = np.clip((frame - 410) / 170, 0.0, 1.0)
            lift = np.clip((frame - 795) / 180, 0.0, 1.0)
            offset = np.array(
                [-0.137, -0.012, 0.066 + 0.082 * (1 - approach) + 0.11 * lift]
            )
            goal = self.reach["initial"] + rot @ offset
            quat = np.array([0.977, 0.0, 0.12, -0.176])
            orientation = np.empty(9)
            mujoco.mju_quat2Mat(orientation, quat / np.linalg.norm(quat))
            actual = d.xmat[wrist].reshape(3, 3)
            angular = 0.5 * np.cross(actual.T, (rot @ orientation.reshape(3, 3)).T).sum(
                axis=0
            )
            residual = np.r_[goal - d.xpos[wrist], 0.20 * angular]
            mujoco.mj_jacBody(m, d, jp, jr, wrist)
            jac = np.vstack((jp[:, va], 0.2 * jr[:, va]))
            delta = jac.T @ np.linalg.solve(jac @ jac.T + 0.0005 * np.eye(6), residual)
            bias = self.reach["servo_offset"]
            bias[:] = np.clip(
                0.995 * bias + np.clip(0.12 * delta, -0.01, 0.01), -0.60, 0.60
            )
            arm = np.clip(arm + bias, *self.joint_ranges[22:].T)
        return np.r_[arm, angles[7:]]

    def yaw(self):
        w, x, y, z = self.data.qpos[3:7]
        return math.atan2(2 * (w * z + x * y), 1 - 2 * (z * z + y * y))

    def _walking_torque(self, q, dq):
        r = self.reach
        if r is None and self.hold_target is not None and self.owner is None:
            return self.standing_torque(q, dq, self.hold_target)
        if r is None or self.owner != r["token"]:
            return super()._walking_torque(q, dq)
        frame = int((self.data.time - r["start"]) * 50)
        if frame != r["frame"]:
            r["frame"] = frame
            if r["steady_target"] is not None:
                r["target"] = r["steady_target"]
            elif r["external"]:
                r["target"] = (
                    r["external_target"]
                    if r["external_target"] is not None
                    else r["initial_arm"]
                )
            else:
                index = min(max(0, frame - 50), len(self.reference) - 1)
                final = self.retarget(self.reference[index])
                blend = min(1.0, frame / 49)
                r["target"] = (1 - blend) * r["initial_arm"] + blend * final
            self.finger_target[7:] = r["target"][7:]
        return self.standing_torque(q, dq, r["target"])

    def standing_torque(self, q, dq, arm):
        target = self.policy.default.copy()
        target[22:] = arm[:7]
        kp, kd = self.policy.kp.copy(), self.policy.kd.copy()
        kp[:15], kd[:15] = 600, 18
        kp[22:], kd[22:] = [60, 60, 60, 60, 40, 40, 40], 1.5
        return kp * (target - q) - kd * dq

    def step(self):
        if not hasattr(self, "hand_motors") or self.mode == "paused":
            return
        if self.reach and self.owner != self.reach["token"]:
            self.reach = None
            self.finger_target[:] = 0
        if self.approach and self._steps % self.decimation == 0:
            self.approach.tick(self)
        for _ in range(2):
            d = self.data
            cmd = (
                6 * (self.finger_target - d.qpos[self.hand_q])
                - 0.5 * d.qvel[self.hand_v]
            )
            d.ctrl[self.hand_motors] = 0 if self.mode == "zero_torque" else cmd
            super().step()
            if self.reach and self.owner == self.reach["token"]:
                self.measure()

    def hand_supports(self, geom):
        digits = set()
        for contact in self.data.contact:
            if contact.efc_address < 0 or geom not in contact.geom:
                continue
            other = contact.geom[1] if contact.geom[0] == geom else contact.geom[0]
            digits.add(self.model.body(int(self.model.geom_bodyid[other])).name)
        return (
            any("right_hand_thumb" in n for n in digits)
            and any("right_hand_index" in n or "right_hand_middle" in n for n in digits)
            and all(
                n.startswith("right_hand_") or n == "right_wrist_yaw_link"
                for n in digits
            )
        )

    def measure(self):
        r, m, d = self.reach, self.model, self.data
        lift = float(d.xpos[r["body"], 2] - r["initial"][2])
        r["peak"] = max(r["peak"], lift)
        good = lift >= 0.05 and self.hand_supports(r["geom"])
        r["held"] = r["held"] + m.opt.timestep if good else 0.0
        r["longest"] = max(r["longest"], r["held"])
        if (
            not r["external"]
            and r["steady_target"] is None
            and r["held"] >= 0.25
            and lift >= 0.07
        ):
            r["steady_target"] = r["target"].copy()
