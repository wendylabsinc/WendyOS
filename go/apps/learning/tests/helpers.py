import base64
import hashlib

import numpy as np

from wendy_learning.contracts import SCHEMA, Task, canonical
from wendy_learning.dataset import Dataset, input_record


def task(family="object-state", dimension=2):
    classes = ["open", "closed"] if family == "object-state" else ["idle", "running"] if family == "acoustic-state" else ["stick", "slip"] if family == "contact-state" else []
    return Task.parse({"schema": SCHEMA, "id": "fixture-task", "family": family,
                       "feature_names": [f"f{i}" for i in range(dimension)], "feature_version": "fixture.v1",
                       "outputs": ["motion"] if family == "local-dynamics" else ["state"],
                       "units": ["m"] if family == "local-dynamics" else [""], "classes": classes,
                       "scope": {"room": "room-v1", "camera": "camera-v1"}, "domain": "simulation",
                       **({"positive_class": classes[-1]} if classes else {})})


def dataset(family="object-state", n=32, dimension=2):
    spec = task(family, dimension)
    records, examples = [], []
    rng = np.random.default_rng(42)
    def retain(value, stream, id_):
        raw = canonical(value)
        ref = {"device": "fixture-device", "app": "fixture-app", "service": "", "stream": stream,
               "record_id": id_, "sha256": hashlib.sha256(raw).hexdigest()}
        records.append({"reference": ref, "payload_base64": base64.b64encode(raw).decode()})
        return ref
    for split in ("train", "validation", "calibration", "test"):
        for i in range(n):
            id_ = f"{split}-{i}"
            values = rng.normal(0, .4, dimension)
            if family in ("object-state", "acoustic-state", "contact-state"):
                values[0] += 2. if i % 2 else -2.
                target = spec.classes[i % 2]
            elif family == "local-dynamics":
                target = [float(values[0] * .7 + values[1] * -.3 + .2)]
            elif family == "normal-operation":
                anomalous = split != "train" and i % 4 == 0
                if anomalous:
                    values += 5.
                target = "anomaly" if anomalous else "normal"
            else:
                values = rng.normal(2., .2, (4, dimension))
                index = i % 4
                values[index] = rng.normal(-2., .2, dimension)
                target = [j == index for j in range(4)]
            inp = input_record(spec, values.tolist(), {"clock": "MUJOCO_SIMULATION", "epoch": split,
                                                       "time_ns": i * 100000000, "error_ns": 0})
            ref = retain(inp, "inputs", id_)
            label = {"schema": SCHEMA + ".label", "input": ref, "target": target,
                     "method": "simulation", "verified": True, "evidence": []}
            label_ref = retain(label, "labels", id_)
            examples.append({"id": id_, "group": f"{split}-episode-{i // 8}", "split": split,
                             "input": ref, "label": label_ref})
    return Dataset.load({"schema": SCHEMA + ".dataset", "task": spec.document(),
                         "examples": examples, "records": records})


class MemoryRecorder:
    """Test recorder only. Production service requires the actual durable socket."""
    device = "fixture-device"
    def __init__(self):
        self.fail = False
        self.records = []

    def record(self, stream, value, **options):
        if self.fail:
            raise OSError("recording unavailable")
        raw = canonical(value)
        sha = hashlib.sha256(raw).hexdigest()
        ref = {"device": "fixture-device", "app": "dev.wendy.learning", "service": "", "stream": stream,
               "record_id": sha, "sha256": sha}
        self.records.append((ref, value, options))
        return ref, raw


def gate(family="object-state"):
    result = {"min_samples": 16, "min_groups": 2, "min_coverage": .8, "max_latency_ms": 100.}
    if family == "local-dynamics":
        result["max_rmse"] = [.01]
    elif family == "normal-operation":
        result.update(max_false_alarm_rate=.1, max_miss_rate=.1)
    else:
        result.update(min_accuracy=.95, max_false_positive_rate=.05)
    return result
