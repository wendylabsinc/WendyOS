"""Stationary object detection for the digital twin over a shared Unix socket."""

from http.server import BaseHTTPRequestHandler
import io
import json
from pathlib import Path
from socketserver import UnixStreamServer
import sys
from urllib.parse import parse_qs, urlsplit

import numpy as np
from PIL import Image

from perception_models import (DETECTOR_MODEL, SAM2_MODEL, SEGMENTER_MODEL, GroundingDinoDetector,
                               PerceptionModels, Sam2Segmenter, Sam3Segmenter)


# Saturated hues in Pillow's 0..255 HSV coordinates. Use the segmented
# pixels so a coloured wall beside an object cannot satisfy its qualifier.
HUES = {"red": (244, 11), "orange": (12, 27), "yellow": (28, 48),
        "green": (49, 111), "blue": (135, 178), "purple": (179, 216),
        "pink": (217, 243)}


def matches_color(query, rgb, mask):
    colors = set(query.split()).intersection(HUES)
    if len(colors) != 1:
        return True
    low, high = HUES[colors.pop()]
    hsv = np.asarray(Image.fromarray(rgb).convert("HSV"))[mask]
    hue, saturation, value = hsv.T
    tint = (hue >= low) & (hue <= high) if low < high else (hue >= low) | (hue <= high)
    return np.mean(tint & (saturation >= 64) & (value >= 40)) >= 0.15


def locate(models, jpeg, query):
    with Image.open(io.BytesIO(jpeg)) as image:
        if image.format != "JPEG" or not all(64 <= n <= 1280 for n in image.size):
            raise ValueError("expected a bounded Go2 JPEG")
        rgb = np.asarray(image.convert("RGB"))
    height, width = rgb.shape[:2]
    objects = []
    for detection in models.infer(rgb, [query]):
        # Intersect the SAM mask with the DINO box so a background mask or
        # an empty mask cannot turn a box proposal into a confirmed match.
        x1, y1, x2, y2 = detection.box_xyxy
        left, top = int(x1), int(y1)
        mask = detection.mask[top:int(np.ceil(y2)), left:int(np.ceil(x2))]
        y, x = np.nonzero(mask)
        if not x.size or not matches_color(query, rgb[top:top + mask.shape[0], left:left + mask.shape[1]], mask):
            continue
        bounds = ((left + x.min()) / width, (top + y.min()) / height,
                  (left + x.max() + 1) / width, (top + y.max() + 1) / height)
        box = [round(1000 * float(value)) for value in bounds]
        if box[2] - box[0] >= 20 and box[3] - box[1] >= 20:
            objects.append({"label": detection.label, "box": box})
    return {"objects": objects}


class Handler(BaseHTTPRequestHandler):
    def address_string(self):
        return "digital-twin"

    def do_POST(self):
        url = urlsplit(self.path)
        queries = parse_qs(url.query).get("query", [])
        if url.path != "/locate" or len(queries) != 1 or not 0 < len(queries[0]) <= 160:
            self.send_error(400, "Expected one object query")
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= 2 * 1024 * 1024:
                raise ValueError("expected one bounded JPEG")
            result = locate(self.server.models, self.rfile.read(length), queries[0])
            body = json.dumps(result).encode()
        except (ValueError, OSError) as exc:
            self.send_error(400, str(exc))
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def service_models():
    try:
        segmenter = Sam3Segmenter(SEGMENTER_MODEL, "cpu")
        socket_name = "grounding-sam3.sock"
    except (OSError, RuntimeError) as err:
        print(f"SAM 3 unavailable ({err}). Loading {SAM2_MODEL}.", file=sys.stderr, flush=True)
        segmenter = Sam2Segmenter(SAM2_MODEL, "cpu")
        socket_name = "grounding.sock"
    return PerceptionModels(GroundingDinoDetector(DETECTOR_MODEL, "cpu"), segmenter), socket_name


if __name__ == "__main__":
    models, socket_name = service_models()
    socket = Path(sys.argv[1]) if len(sys.argv) > 1 else Path("/perception") / socket_name
    socket.unlink(missing_ok=True)
    with UnixStreamServer(str(socket), Handler) as server:
        socket.chmod(0o660)
        server.models = models
        print(f"Serving {models.segmenter.provenance} on {socket}", flush=True)
        server.serve_forever()
