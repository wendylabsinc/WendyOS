"""Read this device's camera and pose, then log each new matching frame."""
import hashlib
import http.client
import json
import sys
import time
from urllib.request import urlopen

SCENE_INPUT = "http://127.0.0.1:18080"


def read_input(name):
    with urlopen(f"{SCENE_INPUT}/{name}", timeout=2) as response:
        return response.read()


def observe(read=read_input):
    pose = json.loads(read("observation.json"))
    frame = read("frame.jpg")
    digest = hashlib.sha256(frame).hexdigest()
    if digest != pose["frame_sha256"]:
        # The camera published its next frame between these two requests.
        return None
    return {
        "entity": pose["entity"],
        "camera": pose["camera"],
        "sequence": pose["sequence"],
        "time_s": pose["time_s"],
        "position_m": pose["position_m"],
        "frame_bytes": len(frame),
        "frame_sha256": digest,
    }


def main():
    previous = None
    while True:
        try:
            sample = observe()
            if sample and sample["sequence"] != previous:
                print(json.dumps(sample), flush=True)
                previous = sample["sequence"]
        except (OSError, http.client.HTTPException, json.JSONDecodeError) as error:
            print(f"Scene input unavailable: {error}", file=sys.stderr, flush=True)
        time.sleep(.25)


if __name__ == "__main__":
    main()
