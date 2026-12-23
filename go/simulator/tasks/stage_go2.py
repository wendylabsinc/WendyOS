"""Stage a separate Go2 task simulator with the pinned WendyOS runtime."""
import hashlib
import json
import shutil
from pathlib import Path

HERE = Path(__file__).resolve().parent


def stage_go2(args, dest):
    from native_stage import stage_native
    from stage import app_manifest
    if not args.room:
        raise ValueError("Pass an imported site project with --room")
    stock = args.wendyos / "go/simulator/go2"
    shutil.copytree(stock, dest, ignore=shutil.ignore_patterns("assets", ".venv", "__pycache__"))
    names = ["workbench.py", "go2_room_robot.py", "robot_profile.py", "room_ros.py", "room_lidar.py",
             "approach.py", "site_project.py", "localize.py", "localize_sensors.py", "observation_diagnostics.py", "replay_observations.py", "localize_episode.py", "episode_trace.py", "diagnostic_export.py", "scenario_environment.py", "transport_faults.py",
             "motion_trial.py", "navigation_control.py", "spawn_setup.py", "native_localize.py", "native_search.py", "search_motion.py", "sensor_noise.py",
             "doorway_benchmark.py", "doorway_episode.py", "twin.html", "twin.js", "start-go2.sh"]
    for name in names:
        shutil.copyfile(HERE/name, dest/name)
    for name in ("room.json", "scene.json"):
        shutil.copyfile(args.room/name, dest/name)
    manifest = json.loads((dest/"scene.json").read_text())
    if manifest.get("profile") != "go2":
        raise ValueError("Import the site with --profile go2 before staging")
    (dest/"skills.json").write_text("[]")
    shutil.copyfile(HERE/"import-wendy-site.py", dest/"import-wendy-site.py")
    for name in ("site_archive.py", "navigation.py", "site_route.py", "go2_localization.py"):
        shutil.copyfile(HERE/name,dest/name)
    sources = {"native":stage_native(args.wendyos,dest)}
    sources["native"]["adapter_files"] = {
        n:hashlib.sha256((HERE/n).read_bytes()).hexdigest() for n in names}
    sources["native"]["robot"] = "go2"
    sources["native"]["scope"] = "Standard twin localization with explicit Go2 capability profile and ROS transport"
    sources["native"]["runtime_files"] = {
        str(p.relative_to(stock)):hashlib.sha256(p.read_bytes()).hexdigest()
        for p in sorted((stock/"go2_sim").glob("*.py"))}
    sources["native"]["assets_lock_sha256"] = hashlib.sha256((stock/"assets.lock.json").read_bytes()).hexdigest()
    (dest/"localization_sources.json").write_text(json.dumps(sources,indent=2))
    shutil.copyfile(stock/"cyclonedds.xml",dest/"task-cyclone.xml")
    extra = '''
RUN apt-get update && apt-get install -y --no-install-recommends ros-humble-foxglove-bridge ros-humble-rosbag2 && rm -rf /var/lib/apt/lists/*
RUN python3 -m pip install --no-cache-dir uv==0.9.9 && UV_NATIVE_TLS=true uv venv --python 3.11 /opt/site-import && uv pip install --python /opt/site-import/bin/python usd-core==26.11
COPY task-cyclone.xml /opt/task-cyclone.xml
ENV TWIN_PORT=8896 TWIN_FOXGLOVE_PORT=8766 TWIN_ROBOT=go2 GO2_VISUAL_DETAIL=full GO2_AUTO_APP_CONTROL=0 ROS_DOMAIN_ID=42 ROS_LOCALHOST_ONLY=0 RMW_IMPLEMENTATION=rmw_cyclonedds_cpp CYCLONEDDS_URI=file:///opt/task-cyclone.xml
'''
    extra += "COPY " + " ".join(names+["room.json","scene.json","skills.json","site_archive.py","import-wendy-site.py",
                                       "navigation.py","site_route.py","go2_localization.py","localization_sources.json","native-localizer"]) + " ./\n"
    extra += 'CMD ["/bin/bash", "/opt/wendy-go2/start-go2.sh"]\n'
    with (dest/"Dockerfile").open("a") as f:
        f.write(extra)
    app = app_manifest("sh.wendy.go2-task-sim",[8896])
    app["frameworks"]["ros2"]["domainId"] = 42
    app["readiness"] = {"tcpSocket":{"port":8896},"timeoutSeconds":120}
    app["entitlements"].append({"type":"persist","name":"episodes","path":"/episodes"})
    (dest/"wendy.json").write_text(json.dumps(app,indent=2))
