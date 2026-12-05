"""Host-side coordination for the private perception recording; the CLI owns both streams."""
import json
from pathlib import Path
import re
import sys

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))
from E2EROS2Fixture import CTR, pid_of, info, record_image, run, require, service_info

def save(path, value):
    with path.open("x") as output:
        json.dump(value, output, indent=2)


class Recording:
    def __init__(self, app):
        self.app = app
        self.art = Path(app).resolve() / "perception"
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


if __name__ == "__main__":
    app, step = sys.argv[1:]
    require(step == "start-peer", "unknown perception step")
    require(re.fullmatch(r"e2e-ros-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", app), "invalid app")
    Recording(app).start_peer()
