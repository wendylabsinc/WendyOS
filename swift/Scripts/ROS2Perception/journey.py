"""Host-side coordination for the private perception recording; the CLI owns both streams."""
import json
import os
from pathlib import Path
import re
import shutil
import stat
import sys

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
sys.path.insert(0, str(HERE))
from E2EROS2Fixture import CTR, pid_of, info, record_image, run, require, service_info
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

    def peer_id(self):
        require(info(self.peer)["Labels"].get("e2e.observer") == self.app, "peer ownership changed")
        pid = pid_of(self.peer)
        birth = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[19]
        require(Path("/proc/self/ns/net").samefile(f"/proc/{pid}/ns/net"), "peer network changed")
        return [pid, birth]

    def restore(self, tool=None):
        if not (self.art / "binding.json").exists():
            return
        if tool is None:
            self.restore_node()
        else:
            print(run(tool, "ros-loopback", "restore", str(self.art)))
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

    def restore_node(self):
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


if __name__ == "__main__":
    app, step, *arguments = sys.argv[1:]
    require(re.fullmatch(r"e2e-ros-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", app), "invalid app")
    scenario = Recording(app)
    {"start-peer": scenario.start_peer, "restore": scenario.restore}[step](*arguments)
