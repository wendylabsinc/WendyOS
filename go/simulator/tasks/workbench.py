"""Run imported sites with the selected WendyOS robot simulation."""

import json
import math
import os
import re
import shutil
import signal
import subprocess
import tempfile
import threading
import time
from collections import deque
from http.server import ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit
from uuid import uuid4

from approach import Approach, edge_placement, stance
from robot_profile import ROBOT, module
Runtime = module("runtime").Runtime
BrowserScene = module("scene").BrowserScene
RobotHandler = module("server").Handler
if ROBOT == "go2":
    from go2_room_robot import RoomRobot
    MAX_ITEMS = 0
else:
    from room_robot import MAX_ITEMS, RoomRobot
from site_project import rotate, routes

CAN_RADIUS = 0.033
CAN_HEIGHT = 0.122
ADAPTERS = {"g1-can-pickup": "drink-can"}


class Bench:
    def __init__(self, runtime, room, storage):
        self.runtime = runtime
        self.room = room
        self.skills = [
            {**s, "kinds": [ADAPTERS[s["id"]]]}
            for s in json.loads(Path("skills.json").read_text())
            if s["id"] in ADAPTERS and ROBOT == "g1"
        ]
        self.base = storage
        self.storage = storage / room["archive"]
        if ROBOT == "go2":
            self.storage /= "go2"
        self.storage.mkdir(parents=True, exist_ok=True)
        self.lock = threading.RLock()
        self.cancel = threading.Event()
        self.item_file = self.storage / "items.json"
        self.items = (
            json.loads(self.item_file.read_text()) if self.item_file.exists() else []
        )
        self.last = None
        self.busy = False
        self.recording = None
        self.last_bag = self.latest_bag()
        self.scores = self.recent_scores()
        self.restore()

    def restore(self):
        sim = self.runtime.sim
        with self.runtime.lock:
            for item in self.items:
                item["picked"] = False
                sim.item_ids[item["slot"]] = item["id"]
                sim.place_can(item["slot"], item["xyz"])

    def move_to_edge(self, data):
        if self.busy or self.runtime.sim.owner or self.recording:
            raise ValueError("Finish the current task and recording first")
        item = next(
            (
                i
                for i in self.items
                if i["id"] == data.get("target") and not i["picked"]
            ),
            None,
        )
        if item is None:
            raise ValueError("Choose a placed object")
        box = next(b for b in self.room["boxes"] if b["name"] == item["surface"])
        sim = self.runtime.sim
        with self.runtime.lock:
            others = [
                sim.data.xpos[sim.model.body(f"loose_{i['slot']}").id].copy()
                for i in self.items
                if i is not item and not i["picked"]
            ]
            uv, xyz = edge_placement(self.room, box, sim.data.qpos[:2], others)
            item.update(uv=uv, xyz=xyz)
            sim.place_can(item["slot"], xyz)
        self.save()
        return item

    def save(self):
        tmp = self.item_file.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.items))
        tmp.replace(self.item_file)

    def place(self, data):
        if self.busy:
            raise ValueError("Wait for the current task to finish")
        if len(self.items) >= MAX_ITEMS:
            raise ValueError("The scene holds up to 24 loose cans")
        b = next(
            (
                b
                for b in self.room["boxes"]
                if b["name"] == data.get("surface")
                and b["category"] in ("Table", "Storage", "Desk", "Counter")
            ),
            None,
        )
        if b is None:
            raise ValueError("Select a tabletop or cabinet top")
        uv = data.get("uv")
        if (
            not isinstance(uv, list)
            or len(uv) != 2
            or not all(
                type(v) in (float, int) and math.isfinite(v) and abs(v) <= 1 for v in uv
            )
        ):
            raise ValueError("Select a point inside the tabletop edge")
        w, d, h = b["size"]
        if min(w, d) <= CAN_RADIUS:
            raise ValueError("Surface is too small")
        x, y = rotate(uv[0] * (w - CAN_RADIUS), uv[1] * (d - CAN_RADIUS), b["a"])
        xyz = [x + b["x"], y + b["y"], b["z"] + h + CAN_HEIGHT / 2]
        if any(
            not a["picked"] and math.dist(a["xyz"], xyz) < 2 * CAN_RADIUS + 0.005
            for a in self.items
        ):
            raise ValueError("Another can occupies that spot")
        slot = len(self.items)
        item = {
            "id": uuid4().hex,
            "slot": slot,
            "name": f"Coke can {slot + 1}",
            "kind": "drink-can",
            "surface": b["name"],
            "uv": uv,
            "xyz": xyz,
            "picked": False,
        }
        with self.runtime.lock:
            self.runtime.sim.item_ids[slot] = item["id"]
            self.runtime.sim.place_can(slot, xyz)
        self.items.append(item)
        self.save()
        return item

    def load_archive(self, payload):
        if self.busy or self.recording or self.runtime.sim.owner is not None:
            raise ValueError(
                "Stop the controller and finish recording before importing a room"
            )
        with tempfile.TemporaryDirectory() as work:
            source = Path(work) / "input.wendysite"
            source.write_bytes(payload)
            project = Path(work) / "project"
            result = subprocess.run(
                [
                    "/opt/site-import/bin/python",
                    "site_project.py",
                    str(source),
                    str(project),
                    "--profile", ROBOT,
                ],
                check=False,
                capture_output=True,
                text=True,
                timeout=60,
            )
            if result.returncode:
                raise ValueError(
                    result.stderr.strip().splitlines()[-1]
                    if result.stderr.strip()
                    else "Site conversion failed"
                )
            manifest = json.loads((project / "scene.json").read_text())
            room = json.loads((project / "room.json").read_text())
        sim = RoomRobot(manifest)
        display = BrowserScene(sim.model)
        rt = self.runtime
        # Read the saved layout before replacing a live world.
        new_store = self.base / room["archive"]
        if ROBOT == "go2":
            new_store /= "go2"
        new_store.mkdir(exist_ok=True, parents=True)
        layout = new_store / "items.json"
        items = json.loads(layout.read_text()) if layout.exists() else []
        config = self.base / ("active-go2.json" if ROBOT == "go2" else "active.json")
        tmp = config.with_suffix(".tmp")
        tmp.write_text(json.dumps({"scene": manifest, "room": room}))
        with rt.observation_lock, rt.lock:
            tmp.replace(config)
            rt.ros_commands.revoke()
            sim.epoch = rt.sim.epoch + 1
            rt.sim = sim
            rt.visual_model = sim.model
            rt.scene = display
            rt.observation_generation += 1
            rt.camera_frame = rt.camera_jpeg = rt.pending_command = None
            self.room, self.storage, self.item_file, self.items = (
                room,
                new_store,
                layout,
                items,
            )
            self.last = None
            self.last_bag = self.latest_bag()
            self.scores = self.recent_scores()
            self.restore()
        return {"name": room["name"], "revision": room["revision"]}

    def observe_items(self):
        sim = self.runtime.sim
        observed = []
        with self.runtime.lock:
            for item in self.items:
                slot = item["slot"]
                xyz = sim.data.xpos[sim.model.body(f"loose_{slot}").id].tolist()
                held = sim.hand_supports(sim.model.geom(f"can_{slot}").id)
                if item["picked"] and not held:
                    item["picked"] = False
                location = (
                    "in hand"
                    if held
                    else "on the floor"
                    if xyz[2] < 0.15
                    else item["surface"]
                    if math.dist(xyz, item["xyz"]) < 0.10
                    else "in room"
                )
                observed.append({**item, "position": xyz, "location": location})
        return observed

    @staticmethod
    def score_row(record):
        return {
            k: record.get(k)
            for k in (
                "id",
                "seed",
                "status",
                "confident",
                "localization_passed",
                "time_to_confidence_s",
                "position_error_m",
                "heading_error_deg",
                "strategy",
                "backend",
                "noise",
                "estimator_revision",
                "goal_error_m",
            )
        }

    def recent_scores(self):
        scores = deque(maxlen=10)
        file = self.storage / "episodes.jsonl"
        if file.is_file():
            with file.open() as stream:
                for line in stream:
                    try:
                        record = json.loads(line)
                    except json.JSONDecodeError:
                        continue
                    if record.get("action") == "localize":
                        scores.append(self.score_row(record))
        return scores

    def state(self):
        with self.lock:
            return {
                "room": self.room,
                "skills": self.skills,
                "items": self.observe_items(),
                "busy": self.busy,
                "surfaces": [
                    b["name"]
                    for b in self.room["boxes"]
                    if b["category"] in ("Table", "Desk", "Storage", "Counter")
                ],
                "last": self.last,
                "world": "room-go2" if ROBOT == "go2" else "room-dex3",
                "robot": ROBOT,
                "foxglove_port": int(os.environ.get("TWIN_FOXGLOVE_PORT", "8765")),
                "capabilities": {"manipulation": ROBOT == "g1", "doorways": ROBOT == "go2", "reliability_environment": 1},
                "localization_scores": list(self.scores),
                "recording": bool(self.recording),
                "bag": self.last_bag,
                "bag_files": sorted(
                    p.name
                    for p in (self.storage / self.last_bag).glob("*")
                    if p.is_file()
                )
                if self.last_bag
                else [],
            }

    def start(self, data):
        if self.busy:
            raise ValueError("Another task is running")
        command = " ".join(str(data.get("command", "")).lower().strip().split())
        target = data.get("target")
        localization = None
        if command == "localize":
            from localize_episode import options

            if self.runtime.sim.owner is not None:
                raise ValueError(
                    "Release the current controller before starting a localization episode"
                )
            if ROBOT == "go2" and data.get("backend", "demo") != "native":
                raise ValueError("Select WendyOS twin for Go2 localization")
            localization = options(self.room, data)
            action = "localize"
            target = localization["destination"]
        elif command == "doorway":
            if ROBOT != "go2":
                raise ValueError("Doorway episodes require the Go2 runtime")
            from doorway_benchmark import scenario
            localization = dict(scenario(data.get("scenario", "open-080")))
            profile = data.get("motion_profile", "handoff")
            if profile not in ("handoff", "smooth"):
                raise ValueError("Select handoff or smooth simulation motion")
            localization["motion_profile"] = profile
            action, target = "doorway", localization["name"]
        elif command.startswith("walk to "):
            name = command.removeprefix("walk to ").removeprefix("area ")
            goal = next(
                (key for key in self.room["goals"] if key.lower() == name), None
            )
            if goal is None:
                raise ValueError("Choose a named area from the list")
            action = "walk"
            target = goal
        else:
            if command.startswith("pick up "):
                name = command.removeprefix("pick up ").removeprefix("the ")
                item = next((a for a in self.items if a["name"].lower() == name), None)
                if item is None and name in ("can", "coke can", "drink can"):
                    matches = [
                        a
                        for a in self.items
                        if a["kind"] == "drink-can" and not a["picked"]
                    ]
                    if len(matches) > 1:
                        raise ValueError("Use the numbered can name")
                    if matches:
                        item = matches[0]
                target = item["id"] if item else None
                command = "g1-can-pickup"
            self.observe_items()
            item = next(
                (a for a in self.items if a["id"] == target and not a["picked"]), None
            )
            if item is None:
                raise ValueError("Choose a placed object")
            if (
                not any(s["id"] == command for s in self.skills)
                or ADAPTERS[command] != item["kind"]
            ):
                raise ValueError("This object has no matching simulation skill")
            target = item["id"]
            action = command
        self.busy = True
        self.cancel.clear()
        record = {
            "id": uuid4().hex,
            "robot": ROBOT,
            "action": action,
            "target": target,
            "site": self.room["archive"],
            "scene_revision": self.room["revision"],
            "started": time.time(),
            "status": "running",
        }
        self.last = record
        threading.Thread(
            target=self.execute,
            args=(record, data.get("controller", "expert"), localization),
            daemon=True,
        ).start()
        return record.copy()

    def execute(self, record, controller, localization):
        try:
            if record["action"] == "localize":
                from localize_episode import run

                result = run(self, record, localization)
            elif record["action"] == "doorway":
                from doorway_episode import run
                result = run(self, record, localization)
            elif record["action"] == "walk":
                result = self.walk(record["target"])
            else:
                item = next(a for a in self.items if a["id"] == record["target"])
                result = self.pickup(item, controller, record)
            with self.lock:
                if self.cancel.is_set():
                    result["success"] = False
                if result["success"] and record["action"] in ADAPTERS:
                    item["picked"] = True
                    self.save()
                record.update(result)
                record["status"] = (
                    "stopped"
                    if self.cancel.is_set()
                    else "passed"
                    if result["success"]
                    else "failed"
                )
        except (
            ValueError,
            KeyError,
            TypeError,
            RuntimeError,
            OSError,
            subprocess.TimeoutExpired,
        ) as exc:
            record.update(
                status="stopped" if self.cancel.is_set() else "failed",
                success=False,
                error=str(exc),
            )
        finally:
            with self.lock:
                record["finished"] = time.time()
                try:
                    with (self.storage / "episodes.jsonl").open("a") as f:
                        f.write(json.dumps(record) + "\n")
                    if record["action"] == "localize":
                        from localize_episode import publish_result

                        self.scores.append(self.score_row(record))
                        publish_result(self.runtime, record)
                finally:
                    self.busy = False

    def pickup(self, item, controller, record):
        rt = self.runtime
        sim = rt.sim
        with rt.lock:
            if self.cancel.is_set() or controller not in ("expert", "ros"):
                raise ValueError("Pickup cancelled or unknown controller")
            body = sim.model.body(f"loose_{item['slot']}").id
            initial = sim.data.xpos[body].copy()
            start = sim.data.qpos[:2].tolist()
            points, yaw = stance(self.room, initial[:2], start)
            token = sim.arm()
            epoch = sim.epoch
            began = sim.data.time
            record.update(
                phase="Walking to " + item["name"],
                object=item["name"],
                surface=item["surface"],
                initial_can_xyz=initial.tolist(),
                start_xy=start,
                epoch=epoch,
                controller=controller,
                required_hold_s=5.0,
            )
        hold = False
        try:
            with rt.lock:
                approach = Approach(self.room, start, points, yaw, token, began)
                sim.approach = approach
            while not self.cancel.wait(0.025):
                with rt.lock:
                    sim._require_owner(token)
                    if approach.error:
                        raise ValueError(approach.error)
                    if approach.done:
                        break
            with rt.lock:
                if self.cancel.is_set():
                    raise ValueError("Pickup stopped")
                sim.begin_reach(item["slot"], token, external=controller == "ros")
                sim.reach["episode"] = record["id"]
                record.update(
                    phase="Grasping " + item["name"],
                    stance_xy=sim.data.qpos[:2].tolist(),
                )
            while not self.cancel.wait(0.025):
                with rt.lock:
                    sim._require_owner(token)
                    r = sim.reach
                    elapsed = sim.data.time - r["start"]
                    if controller == "ros" and (
                        (r["external_time"] is None and elapsed > 8)
                        or (
                            r["external_time"] is not None
                            and time.monotonic() - r["external_time"] > 0.5
                        )
                    ):
                        raise ValueError("External Dex3 joint targets expired")
                    metrics = {
                        "maximum_lift_m": r["peak"],
                        "longest_lifted_hand_contact_s": r["longest"],
                    }
                    record["metrics"] = metrics
                    hold = r["held"] >= 5.0
                    if hold or elapsed > 34:
                        if hold:
                            sim.hold_target = r["target"].copy()
                        record["phase"] = (
                            "Lift verified for " + item["name"]
                            if hold
                            else "Grasp finished"
                        )
                        return {
                            "success": hold,
                            "metrics": metrics,
                            "final_can_xyz": sim.data.xpos[body].tolist(),
                            "duration_sim_s": sim.data.time - began,
                        }
            raise ValueError("Pickup stopped")
        finally:
            with rt.lock:
                sim.approach = None
                sim.reach = None
                if not hold:
                    sim.hold_target = None
                    sim.finger_target[:] = 0
                if sim.owner == token:
                    sim.release(token)

    def walk(self, name):
        import rclpy
        from geometry_msgs.msg import Twist

        rt = self.runtime
        sim = rt.sim
        cell_size = self.room["step"]
        cells = set(map(tuple, self.room["cells"]))
        goal = tuple(self.room["goals"][name])
        with rt.lock:
            previous_sources = set(rt.ros_commands.sources)
            start_xy = sim.data.qpos[:2].copy()
            start = tuple(round(float(v) / cell_size) for v in start_xy)
            parents = routes(cells, start)
            if goal not in parents:
                raise ValueError("The goal is unreachable from this pose")
        node = rclpy.create_node("twin_walk_" + uuid4().hex)
        pub = node.create_publisher(Twist, "/cmd_vel", 1)
        token = None
        sensors = None
        if ROBOT == "go2":
            from localize_sensors import EpisodeSensors
            sensors = EpisodeSensors("walk_" + uuid4().hex, time.time())
        try:
            # Grant only this episode's DDS publisher, after native ingress has seen it.
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline and not self.cancel.wait(0.05):
                pub.publish(Twist())
                infos = node.get_publishers_info_by_topic("/cmd_vel")
                if any(info.node_name != node.get_name() for info in infos):
                    raise ValueError("Another ROS 2 walking publisher is active")
                with rt.lock:
                    candidates = [
                        entry["publisher_gid"]
                        for entry in rt.ros_commands.status()["sources"]
                        if entry["publisher_gid"] not in previous_sources
                        and entry["kind"] == "twist"
                        and not entry["requires_restart"]
                        and entry["age_ms"] < 300
                    ]
                    if len(candidates) > 1:
                        raise ValueError("Ambiguous walking publishers")
                    if len(candidates) == 1 and infos and not self.cancel.is_set():
                        rt.ros_commands.grant(candidates[0])
                        token = rt.ros_commands.token
                        break
            if token is None:
                raise ValueError("Robot did not discover this episode's ROS 2 publisher")
            if sensors is not None:
                ready_deadline = time.monotonic()+2
                while time.monotonic() < ready_deadline and not self.cancel.wait(.05):
                    sensors.spin()
                    if sensors.body_clearance(0) > 0:
                        break
                else:
                    raise ValueError("Walking requires fresh LiDAR")
            path = [goal]
            while path[-1] != start:
                path.append(parents[path[-1]])
            path.reverse()
            points = [
                c
                for i, c in enumerate(path[1:-1], 1)
                if path[i - 1][0] != path[i + 1][0] and path[i - 1][1] != path[i + 1][1]
            ] + [goal]
            if ROBOT == "go2":
                from navigation_control import smooth_grid_path
                points = smooth_grid_path(path, cells)
            deadline = time.monotonic() + 75
            for waypoint_index, (i, j) in enumerate(points):
                arrival_radius = .05 if ROBOT == "go2" and waypoint_index < len(points)-1 else .19
                while time.monotonic() < deadline and not self.cancel.wait(0.035):
                    if sensors is not None:
                        sensors.spin()
                    with rt.lock:
                        if sim.owner != token or sim.mode not in ("moving", "standing"):
                            raise ValueError("Robot control or upright pose was lost")
                        x, y = sim.data.qpos[:2]
                        current = tuple(round(float(v) / cell_size) for v in (x, y))
                        if current not in cells:
                            raise ValueError("Robot left the planned floor clearance")
                        dx, dy = i * cell_size - x, j * cell_size - y
                        error = math.hypot(dx, dy)
                        if error < arrival_radius:
                            break
                        w, qx, qy, qz = sim.data.qpos[3:7]
                        yaw = math.atan2(
                            2 * (w * qz + qx * qy), 1 - 2 * (qy * qy + qz * qz)
                        )
                        vx, vy = rotate(dx, dy, -yaw)
                        twist = Twist()
                        twist.linear.x = max(-0.4, min(0.5, vx * 1.6))
                        twist.linear.y = max(-0.3, min(0.3, vy * 1.6))
                        if ROBOT == "go2":
                            from navigation_control import waypoint_velocity
                            forward, lateral, angular = waypoint_velocity(dx, dy, yaw, arrival_radius=arrival_radius)
                            if (abs(angular) > .001 and sensors.body_clearance(0, width=math.pi) <= .50) or (math.hypot(forward, lateral) > 0 and sensors.body_clearance(math.atan2(lateral, forward)) <= .60):
                                pub.publish(Twist())
                                sim.stop(token)
                                if waypoint_index == len(points)-1 and error <= .25:
                                    # Already inside the existing final scoring tolerance.
                                    # Stop and settle; the independent final pose check below
                                    # still decides success, including any stopping drift.
                                    break
                                raise ValueError(f"Live LiDAR blocked walking at ({x:.2f}, {y:.2f}) toward ({i*cell_size:.2f}, {j*cell_size:.2f}); gap={sensors.body_clearance(math.atan2(lateral, forward)):.2f} m")
                            twist.linear.x, twist.linear.y, twist.angular.z = forward, lateral, angular
                        pub.publish(twist)
                else:
                    raise ValueError("Walk stopped or exceeded 75 s")
            pub.publish(Twist())
            with rt.lock:
                sim.stop(token)
            if self.cancel.wait(0.4):
                raise ValueError("Walk stopped")
            with rt.lock:
                end = sim.data.qpos[:2].tolist()
                error = math.dist(end, [v * cell_size for v in goal])
                return {
                    "success": error <= 0.25 and sim.mode in ("standing", "moving"),
                    "start_xy": start_xy.tolist(),
                    "final_xy": end,
                    "error_m": error,
                    "epoch": sim.epoch,
                }
        finally:
            with rt.lock:
                if token and sim.owner == token:
                    sim.release(token)
                    rt.ros_commands.revoke()
            if sensors is not None:
                sensors.close()
            node.destroy_node()

    def latest_bag(self):
        metadata = max(
            self.storage.glob("bag-*/metadata.yaml"),
            key=lambda f: f.stat().st_mtime,
            default=None,
        )
        return metadata.parent.name if metadata else None

    def record(self):
        if self.recording:
            raise ValueError("A recording is in progress")
        if shutil.disk_usage(self.storage).free < 2 * 1024**3:
            raise ValueError("Less than 2 GiB available for recording")
        bag = f"bag-{uuid4().hex}"
        proc = subprocess.Popen(
            [
                "ros2",
                "bag",
                "record",
                "-a",
                "-b",
                "536870912",
                "-o",
                str(self.storage / bag),
            ],
            start_new_session=True,
        )
        self.recording = (bag, proc)

        def finish():
            while proc.poll() is None:
                if shutil.disk_usage(self.storage).free < 2 * 1024**3:
                    proc.send_signal(signal.SIGINT)
                    proc.wait()
                    break
                time.sleep(0.5)
            with self.lock:
                self.last_bag = (
                    bag if (self.storage / bag / "metadata.yaml").exists() else None
                )
                self.recording = None

        threading.Thread(target=finish, daemon=True).start()
        return {"recording": bag}

    def stop(self):
        self.cancel.set()
        with self.runtime.lock:
            sim = self.runtime.sim
            if sim.owner is not None:
                sim.release(sim.owner)
            self.runtime.ros_commands.revoke()
            sim.approach = None
            sim.hold_target = None
            sim.reach = None
            sim.finger_target[:] = 0
        if self.recording and self.recording[1].poll() is None:
            self.recording[1].send_signal(signal.SIGINT)


class Handler(RobotHandler):
    def do_GET(self):
        path = urlsplit(self.path).path
        bench = self.server.bench
        if path == "/":
            path = "/twin"
        if path in ("/twin", "/twin.js"):
            file = Path("twin.html" if path == "/twin" else "twin.js")
            return self.send(
                200,
                file.read_bytes(),
                "text/html; charset=utf-8" if path == "/twin" else "text/javascript",
            )
        if path == "/camera.jpg":
            noise = getattr(bench.runtime, "sensor_noise", None)
            if noise is not None and noise.profile != "baseline":
                bench.runtime.camera_demand = time.monotonic()
                if noise.camera_jpeg is None:
                    return self.send(503, {"error": "Waiting for a sensor frame"})
                return self.send(200, noise.camera_jpeg, "image/jpeg")
        if path == "/api/profile":
            profile = json.loads(Path("compatibility.json").read_text())
            profile["ros"]["domain_id"] = int(os.environ.get("ROS_DOMAIN_ID", "41"))
            return self.send(200, profile)
        if path == "/api/twin":
            return self.send(200, bench.state())
        if path == "/api/episodes":
            f = bench.storage / "episodes.jsonl"
            return self.send(
                200, f.read_bytes() if f.exists() else b"", "application/x-ndjson"
            )
        if path.startswith("/bags/"):
            _, _, bag, file = (
                path.split("/", 3) if path.count("/") == 3 else ("", "", "", "")
            )
            if (
                len(bag) == 36
                and bag.startswith("bag-")
                and all(c in "0123456789abcdef" for c in bag[4:])
                and (
                    file == "metadata.yaml"
                    or re.fullmatch(re.escape(bag) + r"_\d+\.db3", file)
                )
            ):
                folder = bench.storage / bag
                f = folder / file
                if (folder / "metadata.yaml").is_file() and f.is_file():
                    self.send_response(200)
                    self.send_header("Content-Length", str(f.stat().st_size))
                    self.send_header(
                        "Content-Disposition", f'attachment; filename="{file}"'
                    )
                    self.end_headers()

                    with f.open("rb") as src:
                        shutil.copyfileobj(src, self.wfile)
                    return
            return self.send(404, {})
        return super().do_GET()

    def do_POST(self):
        path = urlsplit(self.path).path
        bench = self.server.bench
        # The imported scene owns its model, reset and object layout.
        if path in ("/api/arm_ros", "/api/disarm_ros"):
            with bench.lock:
                if bench.busy:
                    return self.send(409, {"error": "Finish the active task first"})
                return super().do_POST()
        if not path.startswith("/tasks/"):
            return self.send(405, {"error": "Use the task controls"})
        if self.headers.get("Origin") and urlsplit(
            self.headers["Origin"]
        ).netloc != self.headers.get("Host"):
            return self.send(403, {})
        if self.headers.get("X-Twin-Task") != "1" or self.headers.get(
            "Transfer-Encoding"
        ):
            return self.send(400, {"error": "Expected a twin task request"})
        try:
            n = int(self.headers.get("Content-Length", 0))
            if path == "/tasks/import":
                if not 0 < n <= 141 * 1024 * 1024:
                    raise ValueError("Invalid archive length")
                payload = self.rfile.read(n)
                if len(payload) != n:
                    raise ValueError("Incomplete site archive")
                with bench.lock:
                    result = bench.load_archive(payload)
                return self.send(200, result)
            if not 0 < n <= 4096:
                raise ValueError("Invalid request length")
            data = json.loads(self.rfile.read(n))
            if not isinstance(data, dict):
                raise TypeError("Expected an object")
            with bench.lock:
                if data.get("archive", bench.room["archive"]) != bench.room["archive"]:
                    raise ValueError("The site changed; select the object again")
                if path == "/tasks/place":
                    result = bench.place(data)
                elif path == "/tasks/move-to-edge":
                    result = bench.move_to_edge(data)
                elif path == "/tasks/run":
                    result = bench.start(data)
                elif path == "/tasks/finish-recording":
                    if bench.recording:
                        bench.recording[1].send_signal(signal.SIGINT)
                    result = {}
                elif path == "/tasks/stop":
                    if "episode_id" in data and (
                        not bench.last or bench.last.get("id") != data["episode_id"]
                    ):
                        raise ValueError("The active episode changed; stop was not applied")
                    bench.stop()
                    result = {}
                elif path == "/tasks/reset":
                    if bench.busy:
                        raise ValueError("Stop the current task first")
                    bench.runtime.reset()
                    bench.last = None
                    for item in bench.items:
                        item["picked"] = False
                    bench.restore()
                    bench.save()
                    result = {}
                elif path == "/tasks/record":
                    result = bench.record()
                else:
                    return self.send(404, {})
            self.send(200, result)
        except (
            ValueError,
            TypeError,
            KeyError,
            RuntimeError,
            OSError,
            subprocess.TimeoutExpired,
        ) as exc:
            self.send(409, {"error": str(exc)})


if __name__ == "__main__":
    episode_dir = Path(os.environ.get("TWIN_EPISODE_DIR", "/episodes"))
    active = episode_dir / ("active-go2.json" if ROBOT == "go2" else "active.json")
    config = (
        json.loads(active.read_text())
        if active.exists()
        else {
            "scene": json.loads(Path("scene.json").read_text()),
            "room": json.loads(Path("room.json").read_text()),
        }
    )
    rt = Runtime(render=True, ros=True, simulation=RoomRobot(config["scene"]))
    server = ThreadingHTTPServer((os.environ.get("TWIN_HOST", "0.0.0.0"), int(os.environ.get("TWIN_PORT", "8894"))), Handler)
    server.runtime = rt
    server.bench = Bench(rt, config["room"], episode_dir)
    from room_ros import use_room_observations

    use_room_observations()
    rt.start()
    try:
        server.serve_forever()
    finally:
        rt.close()
