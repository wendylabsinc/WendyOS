"""Bounded MuJoCo traversal of a synthetic doorway with the Bridge planner.

The controller here is a simulation adapter, not ey-go2-control. Ground-truth
pose and fixture occupancy are explicit inputs; no robot service is contacted.
"""
import hashlib
import math
from pathlib import Path
import time

from doorway_benchmark import Fixture, NavigationRefused


def pose(sim):
    x, y = sim.data.qpos[:2]
    w, qx, qy, qz = sim.data.qpos[3:7]
    yaw = math.atan2(2*(w*qz+qx*qy), 1-2*(qy*qy+qz*qz))
    return dict(x=float(x), y=float(y), yaw_rad=yaw)


def collision(sim):
    for c in sim.data.contact[:sim.data.ncon]:
        names = [sim.model.geom(int(g)).name or "" for g in (c.geom1,c.geom2)]
        if any(n.startswith("project_") for n in names):
            return True
    return False


def velocity(action, speed=.2):
    name = action["action"]
    if name in ("rotate_left", "align_left", "rotate_right", "align_right"):
        return (0.,0.,.4 if name.endswith("left") else -.4), math.radians(action["amount"]), True
    direction = {"forward":(1,0),"forward_doorway":(1,0),"backward":(-1,0),
                 "left":(0,1),"nudge_left":(0,1),"right":(0,-1),"nudge_right":(0,-1)}[name]
    return (speed*direction[0],speed*direction[1],0.), action["amount"], False


def clearance(fixture, current, action):
    """Fixture-based range gate, independent from the planner's offered step."""
    import numpy as np
    cells = fixture.grid()
    hits = -16 + (np.argwhere(cells != 1)+.5)*.1
    delta = hits - [current["x"],current["y"]]
    c,s = math.cos(current["yaw_rad"]), math.sin(current["yaw_rad"])
    forward, left = delta[:,0]*c+delta[:,1]*s, -delta[:,0]*s+delta[:,1]*c
    if action["action"] == "forward_doorway":
        front = forward[(forward>0)&(abs(left)<.25)]
        flank = abs(left)[(abs(forward)<.35)]
        return (not len(front) or front.min()>.6) and (not len(flank) or flank.min()>.22)
    return np.linalg.norm(delta,axis=1).min()>.5


def run(bench, record, config):
    from go2_room_robot import RoomRobot
    from go2_sim.scene import BrowserScene
    smooth = config.get("motion_profile", "handoff") == "smooth"
    speed = .3 if smooth else .2
    fixture = Fixture(config)
    sim = RoomRobot(fixture.scene())
    scene = BrowserScene(sim.model)
    rt = bench.runtime
    record.update(fixture.provenance(),mode="mujoco",actions=[],arrived=False,
                  controller="simulation-bounded-velocity", max_actions=40, wall_budget_s=90,
                  max_turn_radps=.4, speed_mps=speed, clearance_tick_s=.05,
                  motion_profile="smooth" if smooth else "handoff",
                  sensor_scope="Fixture occupancy; virtual Go2 ROS sensors remain available")
    record["adapter_files"] = {
        name: hashlib.sha256(Path(__file__).with_name(name).read_bytes()).hexdigest()
        for name in ("doorway_episode.py", "doorway_benchmark.py", "go2_room_robot.py", "robot_profile.py")}
    record["robot_assets"] = {
        name: hashlib.sha256((sim.assets/name).read_bytes()).hexdigest()
        for name in ("robot/go2.xml", "robot/flat.xml", "policy/policy.onnx", "policy/mujoco.yaml")}
    original = None
    token = None
    try:
        with bench.lock, rt.observation_lock, rt.lock:
            if bench.cancel.is_set() or rt.sim.owner is not None or bench.recording:
                raise ValueError("Release control and finish recording before the doorway episode")
            original = (rt.sim,rt.visual_model,rt.scene)
            sim.epoch = rt.sim.epoch+1
            rt.ros_commands.revoke()
            rt.sim,rt.visual_model,rt.scene = sim,sim.model,scene
            rt.observation_generation += 1
            rt.camera_frame = rt.camera_jpeg = rt.pending_command = None
            token = sim.arm()
            epoch = sim.epoch
        deadline = time.monotonic()+90
        plan = fixture.nav.point_plan(fixture.goal, fixture.nav.map(), max_route_m=10.)
        previous_command = None
        previous_turning = False
        for _ in range(40):
            with rt.lock:
                fixture.pose = pose(sim)
                # Freeze physics while replanning so a continuous step cannot
                # advance without its next clearance decision.
                step = fixture.nav.progress(plan["plan_id"])
            if step.get("arrived"):
                record["arrived"] = fixture.pose["x"] >= 1.65 and math.dist(
                    [fixture.pose["x"],fixture.pose["y"]],fixture.goal)<=.4
                break
            action = step["offered_action"]
            command, amount, turning = velocity(action, speed)
            if smooth and previous_command is not None and (turning or previous_turning or command != previous_command):
                with rt.lock:
                    sim.stop(token)
                if bench.cancel.wait(.25):
                    raise ValueError("Doorway episode stopped")
            with rt.lock:
                start = pose(sim)
                began = sim.data.time
            measured = 0.
            previous_yaw = start["yaw_rad"]
            receipt = dict(action, start_pose=start)
            action_wall_start = time.monotonic()
            record["actions"].append(receipt)
            while not bench.cancel.wait(.05):
                with rt.lock:
                    if sim.epoch!=epoch or sim.owner!=token or sim.mode not in ("standing","moving"):
                        raise ValueError("Simulation pose or command ownership lost")
                    if time.monotonic()>deadline or sim.data.time-began>12:
                        raise ValueError("Doorway action/time budget exhausted")
                    current = pose(sim)
                    fixture.pose = current
                    if collision(sim):
                        record["collision"] = True
                        raise ValueError("Robot contacted doorway geometry")
                    if turning:
                        measured += math.atan2(math.sin(current["yaw_rad"]-previous_yaw),math.cos(current["yaw_rad"]-previous_yaw))
                        previous_yaw = current["yaw_rad"]
                        progress = measured*(1 if command[2]>0 else -1)
                    else:
                        dx,dy = current["x"]-start["x"],current["y"]-start["y"]
                        c,s = math.cos(start["yaw_rad"]), math.sin(start["yaw_rad"])
                        progress = ((dx*c+dy*s)*command[0]+(-dx*s+dy*c)*command[1])/speed
                    receipt.update(measured=progress, final_pose=current,
                                   elapsed_sim_s=sim.data.time-began,
                                   elapsed_wall_s=time.monotonic()-action_wall_start)
                    if progress>=amount:
                        if not smooth or turning:
                            sim.stop(token)
                        break
                    if not clearance(fixture,current,action):
                        record["refusal"] = "controller_clearance"
                        sim.stop(token)
                        break
                    sim.command_velocity(*command,token)
            if bench.cancel.is_set():
                raise ValueError("Doorway episode stopped")
            if record.get("refusal"):
                break
            previous_command, previous_turning = command, turning
            if not smooth and bench.cancel.wait(.25):
                raise ValueError("Doorway episode stopped")
        with rt.lock:
            record["final_pose"] = pose(sim)
            record["collision"] = record.get("collision",False) or collision(sim)
        passed = record["arrived"] if config["expectation"]=="arrive" else False
        return dict(success=passed and not record["collision"], arrived=record["arrived"])
    except NavigationRefused as exc:
        record["refusal"] = str(exc)
        return dict(success=config["expectation"]=="refuse" and str(exc) in {
            "no_known_free_route","start_clearance_not_mapped","doorway_too_narrow","doorway_lane_not_clear"},arrived=False)
    except ValueError as exc:
        record["error"] = str(exc)
        return dict(success=False, arrived=False, error=str(exc))
    finally:
        if original is not None:
            with rt.observation_lock, rt.lock:
                record["final_pose"] = pose(sim)
                record["measurements"] = fixture.measurements
                if sim.owner==token:
                    sim.release(token)
                rt.ros_commands.revoke()
                rt.sim,rt.visual_model,rt.scene = original
                rt.sim.reset()
                rt.sim.epoch = max(rt.sim.epoch,sim.epoch+1)
                rt.observation_generation += 1
                rt.camera_frame = rt.camera_jpeg = rt.pending_command = None
