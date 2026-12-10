"""Check the deployed sample apps against a running MuJoCo scene."""
import argparse
import asyncio
import json
import os
import re
import signal
import subprocess
import time
from pathlib import Path

APP = "sh.wendy.examples.scene-observer"


def camera_samples(output):
    records = (json.loads(line) for line in output.splitlines() if line.strip())
    stdout = "".join(r["body"] for r in records if r.get("service") == APP
                     and r.get("attributes", {}).get("stream") == "stdout")
    for line in stdout.splitlines():
        try:
            sample = json.loads(line)
        except json.JSONDecodeError:
            continue  # Bounded log replay can begin or end partway through a line.
        if isinstance(sample, dict) and "sequence" in sample:
            yield sample


def check_camera(name, directory):
    command = ["wendy", "--json", "device", "logs", "--device", f"scene:{name}",
               "--app", APP, "--tail", "12", "--no-follow", "--read-only"]
    source = directory / name / "input/observation.json"
    expected = {}
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        pose = json.loads(source.read_text())
        expected[pose["sequence"]] = pose
        logs = subprocess.run(command, check=True, stdout=subprocess.PIPE, text=True, timeout=10)
        for sample in camera_samples(logs.stdout):
            match = expected.get(sample["sequence"])
            if (match and sample["entity"] == name and sample["frame_bytes"] > 0
                    and all(sample[key] == match[key] for key in ("camera", "time_s", "position_m", "frame_sha256"))):
                return f"{sample['camera']} frame {sample['sequence']}, {sample['frame_bytes']} bytes"
        time.sleep(.25)
    raise RuntimeError(f"{name}: no app log matched a camera frame observed during this check")


async def check_heartbeat(name):
    command = ["wendy", "--json", "device", "logs", "--device", f"scene:{name}"]
    process = await asyncio.create_subprocess_exec(*command, stdout=asyncio.subprocess.PIPE)
    try:
        async with asyncio.timeout(20):
            text = ""
            first = None
            async for line in process.stdout:
                chunk = json.loads(line)
                text = ("" if chunk["gap"] else text[-256:]) + chunk["data"]
                lines = text.split("\n")
                text = lines.pop()
                for record in lines:
                    match = re.search(r"scene-camera app running, heartbeat (\d+)", record)
                    if match:
                        count = int(match[1])
                        if first is not None and count > first:
                            return f"firmware heartbeats {first} and {count}"
                        first = count
            raise RuntimeError(f"{name}: console ended before the sample heartbeat")
    finally:
        if process.returncode is None:
            process.send_signal(signal.SIGINT)
        try:
            await asyncio.wait_for(process.wait(), timeout=3)
        except TimeoutError:
            process.kill()
            await process.wait()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("entities", nargs="*", help="configured entity names (default: all)")
    args = parser.parse_args()
    path = os.environ.get("WENDY_SCENE_SESSION")
    if not path:
        parser.error("source the env.sh printed by the running scene")
    session_file = Path(path)
    session = json.loads(session_file.read_text())
    if session["status"] != "ready":
        parser.error(f"session is {session['status']}")
    for name in args.entities or session["entities"]:
        if name not in session["entities"]:
            parser.error(f"unknown entity {name}")
        if session["entities"][name]["runtime"] == "wendy-agent":
            evidence = check_camera(name, session_file.parent)
        else:
            evidence = asyncio.run(check_heartbeat(name))
        print(f"PASS {name}: {evidence}", flush=True)


if __name__ == "__main__":
    main()
