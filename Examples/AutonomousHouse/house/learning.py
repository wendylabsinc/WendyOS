"""Fit the house's thermal response using Wendy's existing learning lifecycle."""
import json
import os
from pathlib import Path
import threading
import uuid

import numpy as np


class Learner:
    def __init__(self, directory):
        self.directory = Path(directory)
        self.lock = threading.Lock()
        self.jobs = {}

    def submit(self):
        with self.lock:
            if any(value["state"] == "running" for value in self.jobs.values()):
                raise ValueError("a training job is already running")
            if len(self.jobs) >= 20:
                raise ValueError("training job limit reached for this session")
            identity = uuid.uuid4().hex
            job = {"id": identity, "state": "running", "domain": "simulation", "recipe": "local-dynamics"}
            self.jobs[identity] = job
        def run():
            try:
                report = train(self.directory / identity, identity)
                with self.lock:
                    job.update(state="completed", report=report)
            except Exception as error:
                with self.lock:
                    job.update(state="failed", error=str(error))
        threading.Thread(target=run, daemon=True).start()
        return dict(job)

    def status(self, identity):
        with self.lock:
            if identity not in self.jobs:
                raise ValueError("training job not found")
            return dict(self.jobs[identity])


def train(directory, identity):
    # Import lazily so absent training dependencies do not disable house control.
    from wendy_learning.contracts import SCHEMA, Task
    from wendy_learning.dataset import input_record
    from wendy_learning.local import FileRecorder
    from wendy_learning.recording import Recorder
    from wendy_learning.service import LearningService
    from wendy_learning.store import Store
    from .world import World

    directory.mkdir(parents=True, exist_ok=False)
    store = Store(directory / "state")
    try:
        sockets = os.environ.get("WENDY_DATA_STREAM_DIR")
        recorder = Recorder(sockets, "house-calibration-simulator", app="dev.wendy.house") if sockets else FileRecorder(directory / "journal", "house-calibration-simulator")
        service = LearningService(store, recorder)
        spec = Task.parse({"schema": SCHEMA, "id": "house/thermal/" + identity, "family": "local-dynamics",
            "feature_names": ["temperature_c", "equilibrium_c"], "feature_version": "house-thermal-v1",
            "outputs": ["temperature_change_1s"], "units": ["Cel"], "classes": [],
            "scope": {"room": "living_room", "sensor": "simulated-thermometer", "dynamics": "house-v1"}, "domain": "simulation"})
        binding = service.bind(spec.document(), 0)
        rows = []
        simulator = World()
        # Entire calibration episodes stay in one split. No live household motion.
        for split, seed, count in (("train", 931, 96), ("validation", 2741, 32), ("calibration", 4373, 32), ("test", 8191, 32)):
            rng = np.random.default_rng(seed)
            for index in range(count):
                temperature, target = rng.uniform(19, 29, 2)
                simulator.temperature = float(temperature)
                simulator.appliances["air_conditioner"].update(on=True, target_c=float(target))
                acquired = {"clock": "HOUSE_CALIBRATION", "epoch": f"{identity}/{split}/{index // 8}", "time_ns": index * 1_000_000_000, "error_ns": 0}
                inp = input_record(spec, [float(temperature), float(target)], acquired)
                reference = service.record("inputs", inp)
                for _ in range(50):
                    simulator.step()
                label = {"schema": SCHEMA + ".label", "input": reference,
                         "target": [simulator.temperature - float(temperature)], "method": "simulation", "verified": True, "evidence": []}
                label_ref = service.record("labels", label)
                rows.append({"id": f"{split}-{index}", "group": f"{split}-episode-{index // 8}", "split": split, "input": reference, "label": label_ref})
        dataset = service.materialize(spec.document(), rows)
        candidate = service.train(dataset, {"max_seconds": 10., "epochs": 100})
        active = service.activate(candidate, binding["revision"], {"min_samples": 16, "min_groups": 2,
            "min_coverage": .8, "max_latency_ms": 20., "max_rmse": [.03]})
        evaluation = store.get("evaluation", active["evaluation"])
        probe = input_record(spec, [27., 22.], {"clock": "HOUSE_CALIBRATION", "epoch": identity + "/probe", "time_ns": 0, "error_ns": 0})
        probe_ref = service.record("inputs", probe)
        prediction = service.predict(spec.id, probe, probe_ref)
        report = {"domain": "simulation", "dataset_sha256": dataset, "candidate_sha256": candidate,
                  "evaluation": evaluation, "prediction": prediction,
                  "training_source": "Independent simulated calibration episodes, not real home observations",
                  "recording": "Agent-acknowledged Wendy Data streams" if sockets else "Local fsynced Wendy Data files", "directory": str(directory)}
        (directory / "report.json").write_text(json.dumps(report, indent=2, allow_nan=False))
        return report
    finally:
        store.close()
