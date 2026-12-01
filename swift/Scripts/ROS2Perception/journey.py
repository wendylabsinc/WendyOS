"""Host-side coordination for the private perception recording; the CLI owns both streams."""
import base64
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import select
import shutil
import signal
import stat
import subprocess
import sys
import time
import uuid

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
sys.path.insert(0, str(HERE))
from E2EROS2Fixture import CTR, pid_of, info, record_image, run, require, service_info
from read_bag import exposure
import loopback

CLI = ["wendy", "--device", "127.0.0.1:50051", "device"]


def save(path, value):
    with path.open("x") as output:
        json.dump(value, output, indent=2)


class Recording:
    def __init__(self, app):
        self.app = app
        self.name = "p" + app[-12:]
        self.topic = "/" + self.name + "/image_raw"
        self.directory = Path(app).resolve()
        self.art = self.directory / "perception"
        self.peer = app + "-observer"

    def configure_source(self):
        binding = loopback.validate_initial()
        self.art.mkdir(mode=0o700)
        save(self.art / "binding.json", binding)
        (self.art / "download").mkdir(mode=0o700)
        context = self.directory / "talker"
        config = self.directory / "wendy.json"
        manifest = json.loads(config.read_text())
        del manifest["services"]["listener"]
        config.write_text(json.dumps(manifest))
        for file in ("image_source.py", "read_bag.py", "peer.py", "build.stagefile.yaml", "build.stagefile.lock.yaml"):
            shutil.copyfile(HERE / file, context / file)
        (context / "identity").write_text(self.name)

    def configure(self):
        self.configure_source()
        bags = json.loads(run(*CLI, "ros2", "bag", "list", "--json"))
        require(all(b["name"] != self.app for b in bags), "bag already exists")
        save(self.art / "initial-bags.json", bags)

    def start_peer(self):
        source, env, image = service_info(self.app, "talker", device_bus=True)
        require(Path("/proc/self/ns/net").samefile(f"/proc/{source}/ns/net"), "wrong source network")
        # Verify the deployed base and installed packages independently of DDS discovery.
        packages = ["ros-humble-" + x for x in ("rclpy", "sensor-msgs", "std-msgs", "ros2bag", "rosbag2-py",
                                                 "rosbag2-storage-default-plugins", "rmw-cyclonedds-cpp")]
        save(self.art / "source-image.json", record_image(image, source, packages))
        args = [key + "=" + env[key] for key in ("ROS_DOMAIN_ID", "ROS_LOCALHOST_ONLY", "RMW_IMPLEMENTATION",
                                                 "CYCLONEDDS_URI") if key in env]
        run(*CTR, "run", "-d", "--null-io", "--label", "e2e.observer=" + self.app,
            "--with-ns", f"network:/proc/{source}/ns/net", "--with-ns", f"ipc:/proc/{source}/ns/ipc",
            "--mount", f"type=bind,src={self.art}/download,dst=/download,options=rbind:ro",
            image, self.peer, "/usr/bin/env", *args, "/bin/bash", "-c",
            "source /opt/ros/humble/setup.bash && exec python3 /perception/peer.py")
        save(self.art / "peer-id.json", self.peer_id())
        self.observe("present")

    def peer_id(self):
        require(info(self.peer)["Labels"].get("e2e.observer") == self.app, "peer ownership changed")
        pid = pid_of(self.peer)
        birth = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19]
        require(Path("/proc/self/ns/net").samefile(f"/proc/{pid}/ns/net"), "peer network changed")
        return [pid, birth]

    def peer_tmp(self):
        pid, birth = self.peer_id()
        require([pid, birth] == json.loads((self.art / "peer-id.json").read_text()), "peer replaced")
        return Path(f"/proc/{pid}/root/tmp")

    def observe(self, phase):
        path = self.peer_tmp() / "sample.json"
        start = time.monotonic()
        first = None
        while time.monotonic() - start < 40:
            if path.exists():
                s = json.loads(path.read_text())
                fresh = start <= s["time"] <= time.monotonic() and time.monotonic() - s["time"] < 1
                source = self.name + "_source"
                nodes = set(s["nodes"])
                peers = {self.name + "_peer", self.name + "_receiver"}
                good = fresh and peers <= nodes and s["heartbeat"] > 0 and s["images"] > 0
                if phase == "departed":
                    good = good and source not in nodes and not s["writers"]
                else:
                    good = good and source in nodes and s["writers"] == [source]
                if phase == "recording":
                    good = good and "rosbag2_recorder" in s["readers"]
                if good:
                    if first is None or s["time"] - last > 0.8:
                        first = s
                    last = s["time"]
                    if (s["time"] - first["time"] >= 2 and s["heartbeat"] > first["heartbeat"]
                            and (phase == "departed" or s["images"] > first["images"])):
                        if phase == "departed":
                            prior = json.loads((self.art / "before-remove.json").read_text())[-1]
                            require(s["heartbeat"] > prior["heartbeat"], "stale peer heartbeat")
                        self.peer_tmp()
                        save(self.art / (phase + ".json"), [first, s])
                        return
                else:
                    first = None
            time.sleep(.15)
        raise RuntimeError("no fresh DDS observations for " + phase)

    def camera(self):
        start = time.monotonic()
        while time.monotonic() - start < 45:
            cams = json.loads(run(*CLI, "camera", "list", "--json")) or []
            found = [c for c in cams if c.get("topic") == self.topic]
            if found:
                cam, = found
                stable = base64.urlsafe_b64encode(("graph=host:lo;domain=42;topic=" + self.topic).encode())
                require(cam["transport"] == 4 and cam["online"] and 128 <= cam["id"] <= 199
                        and cam["stable_id"] == "ros2:" + stable.decode().rstrip("="), "wrong ROS camera")
                if not cam.get("path"):
                    time.sleep(.2)
                    continue
                require(cam["path"] == f"/dev/video{cam['id']}", "unexpected camera path")
                control = loopback.open_control(json.loads((self.art / "binding.json").read_text()))
                try:
                    identity = loopback.verify_node(control, cam["id"], "ROS 2 " + self.topic)
                    save(self.art / "video-node.json", identity)
                finally:
                    os.close(control)
                save(self.art / "camera.json", cam)
                return cam
            time.sleep(.4)
        raise RuntimeError("Image writer never appeared as a camera")

    def camera_inventory(self, timeout=15):
        output = subprocess.check_output([*CLI, "camera", "list", "--json"], timeout=timeout)
        cameras = json.loads(output)
        require(isinstance(cameras, list), "expected a public camera listing")
        return sorted(cameras, key=lambda cam: cam.get("id", 0))

    def configure_camera(self):
        self.configure_source()
        initial = self.camera_inventory()
        require(all(cam.get("topic") != self.topic for cam in initial), "publisher topic already listed")
        save(self.art / "initial-cameras.json", initial)

    def watch_camera(self):
        camera = self.camera()
        baseline = json.loads((self.art / "initial-cameras.json").read_text())
        require(not any(cam.get(key) == camera[key] for cam in baseline
                        for key in ("id", "stable_id", "path")), "camera identity was already occupied")
        first = self.view(camera, False)
        listed = self.camera_inventory()
        matches = [cam for cam in listed if cam.get("topic") == self.topic]
        require(len(matches) == 1 and all(matches[0].get(k) == camera[k]
                for k in ("stable_id", "id", "path", "transport", "online")),
                "camera identity changed after cancellation")
        require([cam for cam in listed if cam.get("topic") != self.topic] == baseline, "other camera inventory changed")
        save(self.art / "cameras-after-cancel.json", listed)
        later = self.view(camera, True)
        seen = first + later
        require([phase for phase, _ in seen] == [0, 1, 2] and seen[0][1] < seen[1][1] < seen[2][1],
                "reopened camera did not show a later exposure")
        save(self.art / "viewed.json", seen)
        self.observe("before-remove")

    def camera_departed(self):
        baseline = json.loads((self.art / "initial-cameras.json").read_text())
        deadline = time.monotonic() + 45
        while (remaining := deadline - time.monotonic()) > 0:
            if self.camera_inventory(min(remaining, 15)) == baseline:
                # The same peer must keep receiving fresh heartbeats without the writer.
                self.observe("departed")
                settled = self.camera_inventory()
                require(settled == baseline, "camera inventory did not stay restored")
                save(self.art / "cameras-after-remove.json", settled)
                return
            time.sleep(.4)
        raise RuntimeError("removed publisher remained in the camera list")

    def set_phase(self, phase):
        tmp = self.peer_tmp()
        (tmp / "phase.new").write_text(str(phase))
        os.replace(tmp / "phase.new", tmp / "request-phase")

    def view(self, camera, reopen):
        tag = "reopen" if reopen else "view"
        selector = ["--stable-id", camera["stable_id"]] if reopen else ["--id", str(camera["id"])]
        pipeline = ["gst-launch-1.0", "-q", "fdsrc", "!", "tee", "name=t", "!", "queue", "!", "filesink",
                    "location=" + str(self.art / (tag + ".h264")), "t.", "!", "queue", "!", "typefind",
                    "!", "h264parse", "!", "openh264dec", "!", "videoconvert", "!",
                    "video/x-raw,format=GRAY8,width=320,height=240", "!", "fdsink", "fd=1", "sync=false"]
        if reopen:
            self.set_phase(2)
        with child(self.art, tag, [*CLI, "camera", "view", *selector, "--stdout", "--json"],
                   stdout=subprocess.PIPE) as view, child(self.art, tag+"-decoder", pipeline,
                   stdin=view.stdout, stdout=subprocess.PIPE) as decoder:
            view.stdout.close()
            frames = bytearray()
            seen = []
            for phase in ([2] if reopen else [0, 1]):
                if phase == 1:
                    self.set_phase(phase)
                deadline = time.monotonic() + 45
                while True:
                    left = deadline - time.monotonic()
                    require(left > 0 and select.select([decoder.stdout], [], [], left)[0], "camera phase timeout")
                    block = os.read(decoder.stdout.fileno(), 320*240-len(frames))
                    require(block, "camera stream ended unexpectedly")
                    frames.extend(block)
                    if len(frames) == 320*240:
                        pair = exposure(frames)
                        if pair[0] == phase:
                            (self.art / f"phase-{phase}.gray").write_bytes(frames)
                            seen.append(pair)
                            frames.clear()
                            break
                        frames.clear()
            # Closing the view is part of the workflow; drain decoder output so EOF can flush normally.
            require(view.poll() is None, "viewer exited before cancellation")
            view.send_signal(signal.SIGINT)
            # Drain stdout until EOF so neither pipeline can block on a full pipe.
            tail, _ = decoder.communicate(timeout=12)
            rc = view.wait(timeout=3)
            diag = (self.art / (tag + ".stderr")).read_bytes()
            errors = [json.loads(line)["error"]["code"] for line in diag.splitlines()
                      if line.startswith(b'{"error":')]
            require((rc, errors) in ((0, []), (1, ["context_canceled"])), "viewer cancellation failed")
            require(decoder.returncode == 0 and len(tail) % (320*240) == 0, "incomplete decoded stream")
        return seen

    def restore(self):
        if not (self.art / "binding.json").exists():
            return
        binding = json.loads((self.art / "binding.json").read_text())
        require(not run(*CTR, "containers", "ls", "-q") and len(run(*CTR, "tasks", "ls").splitlines()) == 1,
                "private runtime still occupied; preserve video node and bag")
        fd = loopback.open_control(binding)
        try:
            # A discovery failure can precede the public listing. Require the
            # exact run-unique source label, initially vacant range and owner.
            candidates = [p for p in loopback.SYS.iterdir() if p.name != "video63"]
            if candidates:
                node, = candidates
                match = re.fullmatch(r"video(1[0-9]{2})", node.name)
                require(match and 128 <= int(match[1]) <= 199, "foreign video device")
                nr = int(match[1])
                label = "ROS 2 " + self.topic
                identity = loopback.verify_node(fd, nr, label)
                observed = self.art / "video-node.json"
                if observed.exists():
                    require(identity == json.loads(observed.read_text()), "dynamic node replaced")
                loopback.remove(fd, nr, label, identity)
            loopback.validate_initial()
        finally:
            os.close(fd)
        baseline = self.art / "initial-bags.json"
        if baseline.exists():
            initial = json.loads(baseline.read_text())
            bags = json.loads(run(*CLI, "ros2", "bag", "list", "--json"))
            require([b for b in bags if b["name"] != self.app] == initial, "foreign bag inventory changed")
            path = Path("/var/wendy/ros2-bags") / self.app
            if path.exists():
                require(path.resolve(strict=True) == path and path.is_dir() and
                        all(b["name"] != self.app for b in initial), "bag ownership mismatch")
                files = list(path.iterdir())
                allowed = re.compile(re.escape(self.app) + r"_\d+\.db3(?:-shm|-wal|-journal)?")
                require(all(stat.S_ISREG(f.lstat().st_mode) and
                            (f.name == "metadata.yaml" or allowed.fullmatch(f.name)) for f in files),
                        "unexpected bag member; preserve for inspection")
                # Keep even a partial recording before disposing of the owned bag.
                shutil.copytree(path, self.art / "device-original")
                for f in files:
                    f.unlink()
                path.rmdir()
            require(json.loads(run(*CLI, "ros2", "bag", "list", "--json")) == initial, "bag restore failed")

    def record(self):
        camera = self.camera()
        with child(self.art, "bag-record", [*CLI, "ros2", "bag", "record", self.topic,
                                            "--domain", "42", "--output", self.app, "--json=false"]) as recorder:
            self.observe("recording")
            seen = self.view(camera, False) + self.view(camera, True)
            require(seen[0][1] < seen[1][1] < seen[2][1], "viewer repeated an old exposure")
            require(recorder.poll() is None, "recording exited during view")
            recorder.send_signal(signal.SIGINT)
            require(recorder.wait(timeout=35) == 0, "bag finalization failed")
        save(self.art / "viewed.json", seen)

    def verify(self):
        view = (self.art / "viewed.json").read_text()
        self.peer_tmp()
        reader = run(*CTR, "tasks", "exec", "--exec-id", "read-" + uuid.uuid4().hex,
                     self.peer, "/bin/bash", "-c",
                     'source /opt/ros/humble/setup.bash && exec python3 /perception/read_bag.py "$1" "$2"',
                     "_", "/download/" + self.app, view)
        # ROS storage diagnostic messages may also be written to stdout.
        (self.art / "reader.stdout").write_text(reader)
        proof, = [json.loads(line) for line in reader.splitlines() if line.startswith("{")]
        require(proof["topic"] == self.topic and proof["viewed"] == json.loads(view), "wrong reader result")
        save(self.art / "bag-reader.json", proof)
        self.observe("before-remove")


@contextmanager
def child(directory, name, args, **pipes):
    save(directory / (name + "-argv.json"), args)
    with (directory / (name + ".stderr")).open("xb") as err, (directory / (name + ".stdout")).open("xb") as out:
        pipes.setdefault("stdout", out)
        pipes.setdefault("stdin", subprocess.DEVNULL)
        proc = subprocess.Popen(args, stderr=err, **pipes)
        try:
            yield proc
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=5)
            save(directory / (name + "-exit.json"), proc.returncode)


if __name__ == "__main__":
    app, step = sys.argv[1:]
    require(re.fullmatch(r"e2e-ros-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", app), "invalid app")
    scenario = Recording(app)
    if step == "departed":
        scenario.observe(step)
    else:
        {"configure": scenario.configure, "start-peer": scenario.start_peer,
         "record": scenario.record, "verify": scenario.verify, "restore": scenario.restore,
         "configure-camera": scenario.configure_camera, "watch-camera": scenario.watch_camera,
         "camera-departed": scenario.camera_departed}[step]()
