"""Verify two fresh predictions for the requested model, camera and room."""
import argparse
import json
from pathlib import Path
import time
from urllib.request import urlopen


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("url")
    parser.add_argument("model", type=Path, help="Prepared model directory containing camera.json")
    parser.add_argument("--timeout", type=float, default=75)
    args = parser.parse_args()
    camera = json.loads((args.model/"camera.json").read_text())
    model = json.loads((args.model/"pose-model.json").read_text())
    stop = time.monotonic() + args.timeout
    previous = None
    last_error = "No response"
    while time.monotonic() < stop:
        try:
            with urlopen(args.url.rstrip("/")+"/api/pose", timeout=6) as response:
                data = json.load(response)
            if (data["status"] != "estimate" or data["camera"] != camera["id"] or data["source"] != camera["source"]
                or data.get("pose_mode", "corroborated") != camera.get("display_pose_mode", "corroborated")
                or data["pose_model_sha256"] != model["model_sha256"] or data["room_sha256"] != camera["room_sha256"]
                or data["frame"] != model["frame"] or not data["captured_at"] <= time.time() < data["expires_at"]
                or data["physical_accuracy_measured"] is not False):
                raise ValueError("Estimate identity or freshness check failed")
            key = data["run_id"], data["sequence"]
            if previous and key[0] == previous[0] and key[1] > previous[1]:
                print(json.dumps({k:data[k] for k in ("camera","frame","sequence","captured_at","pose")}))
                return
            previous = key
            last_error = "Waiting for a second distinct live frame"
        except (OSError, KeyError, ValueError) as exc:
            last_error = str(exc)
        time.sleep(1)
    raise SystemExit(last_error)


if __name__ == "__main__":
    main()
