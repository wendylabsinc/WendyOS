"""Read-only readiness: loaded model, healthy runtime and expected model alias."""
import json
import os
from pathlib import Path
import sys
import urllib.request
import urllib.error

from http_transport import open_request


def check(base="http://127.0.0.1:18090", key=None):
    pin = json.loads((Path(__file__).resolve().parent / "pins.json").read_text())
    key = key if key is not None else os.environ["INFERENCE_API_KEY"]
    for path in ["/health", "/v1/models"]:
        request = urllib.request.Request(base + path, headers={"Authorization": "Bearer " + key})
        try:
            with open_request(request, timeout=3) as response:
                data = json.load(response)
        except urllib.error.HTTPError as error:
            with error:
                raise ValueError(f"Readiness endpoint returned HTTP {error.code}") from error
        if path == "/health" and data.get("status") != "ok":
            raise ValueError("llama-server has not loaded the model")
        if path == "/v1/models" and [m.get("id") for m in data.get("data", [])] != [pin["model"]["alias"]]:
            raise ValueError("The serving model differs from the pinned model")
    return {"status": "ready", "model": pin["model"]["alias"]}


if __name__ == "__main__":
    try:
        print(json.dumps(check()))
    except Exception as error:
        print(f"not ready: {type(error).__name__}: {error}", file=sys.stderr)
        sys.exit(1)
