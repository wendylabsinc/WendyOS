"""Choose a Go2 remote button using only the front camera image."""
import base64
import io
import json
from urllib.request import Request, urlopen

from PIL import Image

MODEL = "qwen3-vl:4b-instruct"
OLLAMA = "http://127.0.0.1:11434/api/chat"
ACTIONS = {"forward": "w", "turn_left": "q", "turn_right": "e", "stop": None}
# Image coordinates range from 0 to 1000. These thresholds are for the
# sample's tan case and front camera lens, and do not use scene coordinates.
CLOSE_WIDTH = 420
LEFT = 400
RIGHT = 600


def scripted_box(frame):
    """Find the largest contiguous tan face at floor level."""
    with Image.open(io.BytesIO(frame)) as source:
        image = source.convert("RGB").resize((128, 96), Image.Resampling.BOX)
    width, height = image.size
    mask = set()
    for pixel, (r, g, b) in enumerate(image.get_flattened_data()):
        y, x = divmod(pixel, width)
        if y >= height * .37 and r > 65 and 1.19 * g < r < 1.52 * g and 1.2 * b < g < 1.8 * b:
            mask.add((x, y))
    largest = []
    while mask:
        component = [mask.pop()]
        for x, y in component:
            for neighbor in ((x - 1, y), (x + 1, y), (x, y - 1), (x, y + 1)):
                if neighbor in mask:
                    mask.remove(neighbor)
                    component.append(neighbor)
        if len(component) > len(largest):
            largest = component
    if len(largest) < 12:
        raise ValueError("tan floor box missing from the camera")
    xs, ys = zip(*largest)
    return [round(1000 * min(xs) / width), round(1000 * min(ys) / height),
            round(1000 * (max(xs) + 1) / width), round(1000 * (max(ys) + 1) / height)]


def chat(model, prompt, properties, image=None):
    message = {"role": "user", "content": prompt}
    if image is not None:
        message["images"] = [base64.b64encode(image).decode("ascii")]
    payload = {"model": model, "stream": False, "think": False,
               "messages": [message],
               "format": {"type": "object", "properties": properties, "required": list(properties),
                          "additionalProperties": False},
               "options": {"temperature": 0, "seed": 7, "num_ctx": 4096, "num_predict": 180}}
    request = Request(OLLAMA, json.dumps(payload).encode(), {"Content-Type": "application/json"})
    with urlopen(request, timeout=90) as response:
        result = json.load(response)
    if result.get("done") is not True or result.get("model") != model:
        raise ValueError("Ollama returned an incomplete response or a different model")
    def unique(pairs):
        fields = dict(pairs)
        if len(fields) != len(pairs):
            raise ValueError("duplicate model response field")
        return fields
    fields = json.loads(result["message"]["content"], object_pairs_hook=unique)
    if type(fields) is not dict or fields.keys() != properties.keys():
        raise ValueError("unexpected fields from Ollama")
    return fields


def decide(policy, model, frame):
    if policy == "qwen":
        detection = chat(model,
            "Locate the TAN / brown rectangular storage case resting directly on the floor. "
            "Ignore boxes on shelves, the narrow blue case and yellow floor markings. "
            "Return its bounding box [left, top, right, bottom] normalized from 0 to 1000 "
            "for this image. Return an empty box if you cannot see it.",
            {"box": {"type": "array", "items": {"type": "integer"}, "maxItems": 4}}, frame)
        box = detection["box"]
    else:
        box = scripted_box(frame)
    if (not isinstance(box, list) or len(box) != 4 or any(type(v) is not int for v in box)
            or not (0 <= box[0] < box[2] <= 1000 and 0 <= box[1] < box[3] <= 1000)):
        raise ValueError("no usable tan floor box in the camera")
    center = (box[0] + box[2]) // 2
    width = box[2] - box[0]
    if policy == "qwen":
        decision = chat(model,
            f"You are driving a quadruped closer to a tan floor box. From this camera frame "
            f"your target detector reports center x={center} and width={width}, on a 0 to 1000 image. "
            f"Apply these buttons in order:\n1. If width >= {CLOSE_WIDTH} then stop.\n"
            f"2. If center x > {RIGHT} then turn_right.\n3. If center x < {LEFT} then turn_left.\n"
            "4. Otherwise forward.\nState the first matching comparison, then choose the corresponding button.",
            {"reason": {"type": "string"}, "action": {"type": "string", "enum": list(ACTIONS)}})
        action = decision["action"]
        if type(action) is not str or action not in ACTIONS or type(decision["reason"]) is not str:
            raise ValueError("invalid button or explanation from Ollama")
        observation = decision["reason"]
    else:
        if width >= CLOSE_WIDTH:
            action = "stop"
        elif center > RIGHT:
            action = "turn_right"
        elif center < LEFT:
            action = "turn_left"
        else:
            action = "forward"
        observation = f"Tan face centered at {center}, width {width} of 1000"
    return {"action": action, "observation": observation, "box": box}
