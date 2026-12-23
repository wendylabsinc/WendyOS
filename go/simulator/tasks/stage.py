"""Assemble isolated WendyOS G1 and Dex3 simulator app contexts."""

import argparse
import hashlib
import json
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent


def app_manifest(app_id, ports):
    return {
        "appId": app_id,
        "version": "1.0.0",
        "platform": "linux",
        "entitlements": [
            {"type": "network", "mode": "host"},
            *[{"type": "http", "port": p} for p in ports],
        ],
        "frameworks": {
            "ros2": {
                "distro": "humble",
                "rmw": "rmw_cyclonedds_cpp",
                "domainId": 41,
                "scope": "device",
            }
        },
    }


def stage(args, dest):
    if args.kind == "go2":
        from stage_go2 import stage_go2
        return stage_go2(args, dest)
    stock = args.wendyos / "go/simulator/g1"
    if args.kind == "dex3":
        subprocess.run(
            [
                sys.executable,
                HERE / "prepare_dex3.py",
                dest,
                "--wendyos",
                args.wendyos,
                "--expert",
                args.expert,
                "--runtime",
                args.runtime,
            ],
            check=True,
        )
        shutil.copyfile(HERE / "dex3_worker.py", dest / "dex3_worker.py")
        extra = 'COPY dex3_worker.py /app/\nCMD ["python", "dex3_worker.py"]\n'
        manifest = app_manifest("sh.wendy.dex3-task-sim", [])
    else:
        if not args.room:
            raise ValueError("Pass the site project with --room")
        shutil.copytree(
            stock, dest, ignore=shutil.ignore_patterns("assets", ".venv", "__pycache__")
        )
        for name in (
            "workbench.py",
            "robot_profile.py",
            "room_robot.py",
            "room_ros.py",
            "approach.py",
            "localize.py",
            "localize_episode.py", "scenario_environment.py", "transport_faults.py",
            "episode_trace.py", "diagnostic_export.py",
            "spawn_setup.py",
            "localize_sensors.py", "observation_diagnostics.py", "replay_observations.py",
            "motion_trial.py", "navigation_control.py",
            "native_localize.py",
            "native_search.py",
            "search_motion.py",
            "room_lidar.py",
            "mjlab_policy.py",
            "mjlab-policy.lock.json",
            "sensor_noise.py",
            "site_project.py",
            "twin.html",
            "twin.js",
            "start-g1.sh",
        ):
            shutil.copyfile(HERE / name, dest / name)
        shutil.copyfile(
            HERE / "skills.json",
            dest / "skills.json",
        )
        for name in ("room.json", "scene.json"):
            shutil.copyfile(args.room / name, dest / name)
        shutil.copyfile(
            HERE / "import-wendy-site.py", dest / "import-wendy-site.py"
        )
        shutil.copyfile(
            HERE / "site_archive.py", dest / "site_archive.py"
        )
        standard_files = {}
        for name in (
            "g1_site_localization.py",
            "go2_localization.py",
            "g1_route.py",
            "site_route.py",
            "navigation.py",
            "site_camera.py", "site_find.py",
        ):
            source = HERE / name
            shutil.copyfile(source, dest / name)
            standard_files["demo/ey-room-perception/" + name] = hashlib.sha256(
                source.read_bytes()
            ).hexdigest()
        from native_stage import stage_native

        sources = {
            "demo": {
                "implementation": "G1SiteLocalization.align",
                "revision": hashlib.sha256(
                    json.dumps(standard_files, sort_keys=True).encode()
                ).hexdigest(),
                "files": standard_files,
            },
            "native": stage_native(args.wendyos, dest),
        }
        adapter_files = {
            name: hashlib.sha256((HERE / name).read_bytes()).hexdigest()
            for name in (
                "robot_profile.py",
                "room_robot.py",
                "localize.py",
                "localize_sensors.py", "observation_diagnostics.py", "replay_observations.py",
                "localize_episode.py", "scenario_environment.py", "transport_faults.py",
                "episode_trace.py", "diagnostic_export.py",
                "spawn_setup.py",
                "motion_trial.py", "navigation_control.py",
                "native_localize.py",
                "native_search.py",
                "search_motion.py",
                "room_lidar.py",
                "mjlab_policy.py",
                "mjlab-policy.lock.json",
                "sensor_noise.py",
            )
        }
        for source in sources.values():
            source["adapter_files"] = adapter_files
        (dest / "localization_sources.json").write_text(json.dumps(sources, indent=2))
        subprocess.run(
            [
                sys.executable,
                stock / "tools/fetch_assets.py",
                "--lock",
                HERE / "mjlab-policy.lock.json",
                "--output-dir",
                dest / "mjlab-policy",
            ],
            check=True,
        )
        lock = HERE / "menagerie.lock.json"
        fetch = [
            sys.executable,
            stock / "tools/fetch_assets.py",
            "--lock",
            lock,
            "--output-dir",
            dest / "dex3-robot",
        ]
        if args.robot:
            shutil.copytree(args.robot, dest / "dex3-robot")
        else:
            subprocess.run(fetch, check=True, stdout=subprocess.DEVNULL)
        subprocess.run(
            [
                sys.executable,
                stock / "tools/fetch_assets.py",
                "--lock",
                lock,
                "--output-dir",
                dest / "dex3-robot",
                "--check",
            ],
            check=True,
            stdout=subprocess.DEVNULL,
        )
        rollout = args.expert / "rollout.npz"
        digest = json.loads(
            (args.wendyos / "Examples/G1CokeDemo/assets.lock.json").read_text()
        )["files"]["expert/rollout.npz"]["sha256"]
        if hashlib.sha256(rollout.read_bytes()).hexdigest() != digest:
            raise ValueError("Expert rollout SHA-256 differs from Wendy's asset lock")
        shutil.copyfile(rollout, dest / "rollout.npz")
        extra = """RUN apt-get update && apt-get install -y --no-install-recommends ros-humble-foxglove-bridge ros-humble-rosbag2 && rm -rf /var/lib/apt/lists/*
RUN python3 -m pip install --no-cache-dir uv==0.9.9 && UV_NATIVE_TLS=true uv venv --python 3.11 /opt/site-import && uv pip install --python /opt/site-import/bin/python usd-core==26.11
RUN python3 -m pip install --no-cache-dir protobuf==6.33.0 websockets==15.0.1
COPY site_archive.py import-wendy-site.py ./
COPY dex3-robot ./dex3-robot
COPY mjlab-policy ./mjlab-policy
COPY mjlab_policy.py mjlab-policy.lock.json ./
COPY rollout.npz ./
COPY robot_profile.py room.json scene.json skills.json workbench.py room_robot.py room_ros.py approach.py localize.py localize_sensors.py localize_episode.py episode_trace.py diagnostic_export.py observation_diagnostics.py replay_observations.py scenario_environment.py transport_faults.py spawn_setup.py motion_trial.py navigation_control.py native_localize.py native_search.py search_motion.py room_lidar.py sensor_noise.py localization_sources.json native-localizer g1_site_localization.py go2_localization.py g1_route.py site_route.py navigation.py site_camera.py site_find.py site_project.py twin.html twin.js start-g1.sh ./
CMD ["/bin/bash", "/opt/wendy-g1/start-g1.sh"]
"""
        manifest = app_manifest("sh.wendy.g1-task-sim", [8894])
        manifest["readiness"] = {"tcpSocket": {"port": 8765}, "timeoutSeconds": 120}
        manifest["entitlements"].append(
            {"type": "persist", "name": "episodes", "path": "/episodes"}
        )
    shutil.copyfile(stock / "cyclonedds.xml", dest / "task-cyclone.xml")
    with (dest / "Dockerfile").open("a") as f:
        f.write(
            "\nCOPY task-cyclone.xml /opt/task-cyclone.xml\nENV ROS_DOMAIN_ID=41 ROS_LOCALHOST_ONLY=0 RMW_IMPLEMENTATION=rmw_cyclonedds_cpp CYCLONEDDS_URI=file:///opt/task-cyclone.xml\n"
            + extra
        )
    (dest / "wendy.json").write_text(json.dumps(manifest, indent=2))


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("kind", choices=["g1", "go2", "dex3"])
    p.add_argument("output", type=Path)
    p.add_argument("--room", type=Path)
    p.add_argument(
        "--robot", type=Path, help="Local copy of the pinned Menagerie G1 with hands"
    )
    p.add_argument("--wendyos", type=Path, default=Path(__file__).resolve().parents[3])
    p.add_argument(
        "--expert",
        type=Path,
        default=Path.home() / "Downloads/g1-expert-sim-replay-20260915",
    )
    p.add_argument(
        "--runtime",
        type=Path,
        default=Path.home() / "Downloads/g1-reference-residual-runtime",
    )
    args = p.parse_args()
    if args.output.exists():
        p.error("Choose a new build directory")
    args.output.parent.mkdir(exist_ok=True, parents=True)
    with tempfile.TemporaryDirectory(dir=args.output.parent) as tmp:
        target = Path(tmp) / "stage"
        stage(args, target)
        target.rename(args.output)
