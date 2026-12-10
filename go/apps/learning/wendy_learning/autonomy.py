"""Persistent requests that learn from retained evidence and follow new inputs."""

import logging
import re
import threading
import time

from .contracts import CLASSIFIERS, FAMILIES, SCHEMA, SPLITS, Task, digest, exact_fields, identifier, parse_json
from .dataset import parse_input
from .sources import Indexer, sample_key
from .store import Conflict


WORDS = {
    "room-localization": {"localize", "localization", "lidar", "pose", "scan", "room"},
    "object-state": {"drawer", "door", "closed", "open", "tray", "visual", "object"},
    "acoustic-state": {"sound", "audio", "acoustic", "pump", "compressor"},
    "normal-operation": {"normal", "anomaly", "anomalies", "abnormal", "temperature", "motor"},
    "local-dynamics": {"dynamics", "jacobian", "calibrate", "tool", "displacement"},
    "contact-state": {"slip", "sliding", "contact", "tactile", "grip"},
}


def default_gate(task):
    result = {"min_samples": 16, "min_groups": 2, "min_coverage": .8, "max_latency_ms": 20.}
    if task.family == "local-dynamics":
        limits = {"m": .001, "rad": .01, "N": .1}
        if any(unit not in limits for unit in task.units):
            raise ValueError("provide max_rmse criteria for these dynamics output units")
        result["max_rmse"] = [limits[unit] for unit in task.units]
    elif task.family == "normal-operation":
        result.update(max_false_alarm_rate=.1, max_miss_rate=.1)
    else:
        result["min_accuracy"] = .95
        if task.positive_class:
            result["max_false_positive_rate"] = .05
    return result


class Autonomy:
    def __init__(self, service, *, trainer=None, start=True):
        self.service, self.store, self.trainer = service, service.store, trainer
        self.indexer = Indexer(service)
        self.lock = threading.RLock()
        self.stopped, self.wake = threading.Event(), threading.Event()
        self.thread = None
        for state in self.store.automatic_list("request"):
            if state["status"] == "training":
                state.update(status="discovering", last_fingerprint=None)
                self.store.automatic_put("request", state["id"], state)
        if start:
            self.thread = threading.Thread(target=self.run, name="learning-autonomy", daemon=True)
            self.thread.start()

    def close(self):
        self.stopped.set()
        self.wake.set()
        if self.thread:
            self.thread.join()

    def sources(self):
        # Equivalent contracts from repeated captures form one pool, with all names searchable.
        result = {}
        for source in self.store.automatic_list("source"):
            if source["signature"] not in result:
                result[source["signature"]] = {**source, "aliases": []}
            result[source["signature"]]["aliases"].extend([source["name"], source["id"]])
        return list(result.values())

    def submit(self, request):
        exact_fields(request, ("id", "intent"), ("source", "family", "domain", "gate", "max_fits"))
        identifier(request["id"], "learning request id")
        if len(request["id"]) > 160:
            raise ValueError("learning request id must contain at most 160 characters")
        if not isinstance(request["intent"], str) or not 1 <= len(request["intent"]) <= 1000:
            raise ValueError("intent requires 1..1000 characters")
        if request.get("domain", "physical") not in ("physical", "simulation"):
            raise ValueError("unknown execution domain")
        if request.get("family") is not None and request["family"] not in FAMILIES:
            raise ValueError("unsupported family")
        if request.get("source") is not None:
            identifier(request["source"], "source")
        if type(request.get("max_fits", 3)) is not int or not 1 <= request.get("max_fits", 3) <= 8:
            raise ValueError("max_fits must be 1..8")
        if request.get("gate") is not None and not isinstance(request["gate"], dict):
            raise ValueError("gate must be an object")
        with self.lock:
            old = self.store.automatic_get("request", request["id"])
            if old:
                if old["request"] != request:
                    raise Conflict("request id already names a different intent")
                return old
            self.service.record("lifecycle", {"schema": SCHEMA + ".learn-request", "request": request})
            state = {"id": request["id"], "request": request, "enabled": True, "status": "discovering",
                     "fits": 0, "partitions": {}, "last_ordinal": 0, "predictions": 0,
                     "task_id": "learn/" + request["id"], "label_count_at_fit": 0}
            self.store.automatic_put("request", request["id"], state)
        self.wake.set()
        return state

    def get(self, key):
        value = self.store.automatic_get("request", key)
        if value is None:
            raise ValueError("unknown learning request")
        return value

    def enable(self, key, enabled):
        if type(enabled) is not bool:
            raise ValueError("enabled must be a boolean")
        with self.lock:
            state = self.get(key)
            state.update(enabled=enabled, status="discovering" if enabled else "paused")
            if enabled:
                state.update(last_fingerprint=None, retry_after=0)
            self.store.automatic_put("request", key, state)
        self.wake.set()
        return state

    def feedback(self, key, input_ref, target):
        with self.lock:
            state = self.get(key)
            source = self.store.automatic_get("source", state.get("source", ""))
            if source is None:
                raise ValueError("request has no resolved source")
            task = Task.parse(source["task"])
            inp = parse_json(self.store.read_record(input_ref))
            values = parse_input(inp, task)
            from .dataset import parse_label
            label = {"schema": SCHEMA + ".label", "input": input_ref, "target": target,
                     "method": "operator", "verified": True, "evidence": []}
            parse_label(label, task, input_ref, len(values) if task.family == "room-localization" else None)
            ref = self.service.record("labels", label)
            self.indexer.label(ref, label)
        self.wake.set()
        return {"reference": ref}

    def resolve(self, request):
        tokens = set(re.findall(r"[a-z0-9]+", request["intent"].lower()))
        family = request.get("family")
        if not family:
            scores = {key: len(tokens & words) for key, words in WORDS.items()}
            best = max(scores.values())
            matches = [key for key, score in scores.items() if score == best and score]
            if len(matches) == 1:
                family = matches[0]
        sources = [s for s in self.sources() if s["task"]["domain"] == request.get("domain", "physical")
                   and (not family or s["task"]["family"] == family)]
        if request.get("source"):
            sources = [s for s in sources if s["id"] == request["source"] or request["source"] in s["aliases"]]
        elif len(sources) > 1:
            scored = [(len(tokens & set(re.findall(r"[a-z0-9]+", " ".join(s["aliases"]).lower()))), s) for s in sources]
            best = max(score for score, _ in scored)
            sources = [s for score, s in scored if score == best]
        if len(sources) != 1 or not family and not request.get("source"):
            return None, [{"id": s["id"], "name": s["name"], "family": s["task"]["family"]} for s in sources]
        return sources[0], []

    def tick(self):
        with self.lock:
            self.index_ready = self.indexer.step()
            for state in self.store.automatic_list("request"):
                if not state["enabled"]:
                    continue
                try:
                    self.advance(state)
                    state.pop("error", None)
                except Conflict as error:
                    state.update(status="waiting_for_trainer", error=str(error), last_fingerprint=None,
                                 retry_after=time.time() + 10)
                except Exception as error:
                    logging.exception("autonomous learning request failed")
                    state.update(status="error", error=str(error)[:512], last_fingerprint=None,
                                 retry_after=time.time() + 10)
                # A failed fit must not overwrite a pause submitted while its lock was released.
                if not self.get(state["id"])["enabled"]:
                    state.update(enabled=False, status="paused", inference_mode="unavailable")
                self.store.automatic_put("request", state["id"], state)

    def advance(self, state):
        source, candidates = self.resolve(state["request"])
        if source is None:
            state.update(status="waiting_for_source", candidates=candidates,
                         needs="Select an unambiguous supported source, or wait for recordings to arrive.",
                         latest=None, inference_mode="unavailable")
            return
        source_task = Task.parse(source["task"])
        task_doc = source_task.document()
        task_doc["id"] = state["task_id"]
        task = Task.parse(task_doc)
        slot = self.store.slot(task.id)
        if not slot or slot["task"] != task_doc:
            slot = self.service.bind(task_doc, slot["revision"] if slot else 0)
        if state.get("source_signature") != source["signature"]:
            state.update(source=source["id"], source_signature=source["signature"], partitions={},
                         label_count_at_fit=0, last_fingerprint=None, latest=None, inference_mode="unavailable")
        state.pop("candidates", None)
        samples = self.store.source_samples(source["id"], source["signature"])
        labeled = [s for s in samples if s["label"] and not s["label"].get("conflict")]
        state.update(examples=len(samples), labels=len(labeled),
                     unlabeled=[s["input"] for s in samples if not s["label"]][:8],
                     conflicting_labels=sum(bool(s["label"] and s["label"].get("conflict")) for s in samples))
        groups = list(dict.fromkeys(s["group"] for s in labeled))
        if len(groups) < 12:
            state.update(status="active" if slot["active"] else "waiting_for_labels",
                         needs=f"Need 12 independent 30-second/epoch groups; have {len(groups)}. Supply verified labels for retained inputs.")
        else:
            required_classes = set(task.classes) if task.family in CLASSIFIERS else {"normal", "anomaly"} if task.family == "normal-operation" else set()
            if not state["partitions"] or not state["fits"]:
                # Episodes have unequal lengths. Allocate whole groups until each holdout
                # has enough examples and class coverage, before committing any fit.
                remaining, partitions = list(groups), {}
                for split in reversed(SPLITS[1:]):
                    count, selected, present = 0, 0, set()
                    while remaining and (count < 16 or selected < 2 or not required_classes <= present):
                        group = remaining.pop()
                        partitions[group] = split
                        members = [s for s in labeled if s["group"] == group]
                        count += len(members)
                        selected += 1
                        if required_classes:
                            present.update(s["label"]["target"] for s in members)
                state["partitions"] = partitions
            for group in groups:
                state["partitions"].setdefault(group, "train")
            examples = []
            for sample in labeled:
                split = state["partitions"][sample["group"]]
                if task.family == "normal-operation" and split == "train" and sample["label"]["target"] != "normal":
                    continue
                examples.append({"id": sample_key(sample["input"]), "group": sample["group"], "split": split,
                                 "input": sample["input"], "label": sample["label"]["reference"]})
            fingerprint = digest(examples)
            enough = all(sum(e["split"] == split for e in examples) >= 16 for split in SPLITS)
            state["split_counts"] = {split: sum(e["split"] == split for e in examples) for split in SPLITS}
            if required_classes:
                for split in SPLITS:
                    required = {"normal"} if split == "train" and task.family == "normal-operation" else required_classes
                    present = {s["label"]["target"] for s in labeled if state["partitions"][s["group"]] == split}
                    enough = enough and required <= present
            due = not slot["active"] or len(labeled) - state["label_count_at_fit"] >= 32
            if not enough:
                state.update(status="active" if slot["active"] else "waiting_for_labels", needs="Need at least 16 labeled examples and the required classes in every independent split.")
            elif (due and fingerprint != state.get("last_fingerprint") and state["fits"] < state["request"].get("max_fits", 3)
                  and self.index_ready and time.time() >= state.get("retry_after", 0)):
                sha = self.service.materialize(task_doc, examples)
                state.update(status="training", last_fingerprint=fingerprint, label_count_at_fit=len(labeled), fits=state["fits"] + 1)
                self.store.automatic_put("request", state["id"], state)
                try:
                    # Keep pause/status/source updates responsive while a bounded fit runs.
                    self.lock.release()
                    try:
                        candidate = self.train(sha, state)
                    finally:
                        self.lock.acquire()
                    current = self.get(state["id"])
                    if not current["enabled"] or self.stopped.is_set():
                        state.update(current)
                        return
                    current_source, _ = self.resolve(state["request"])
                    if current_source is None or current_source["signature"] != source["signature"]:
                        state.update(status="discovering", latest=None, inference_mode="unavailable")
                        return
                    slot = self.service.activate(candidate, slot["revision"], state["request"].get("gate") or default_gate(task))
                    state.update(status="active", candidate_sha256=candidate, needs=None)
                except ValueError as error:
                    state.update(status="active" if slot["active"] else "validation_failed", needs=str(error))
            elif slot["active"]:
                state["status"] = "active"
            elif not self.index_ready:
                state.update(status="indexing", needs="Finishing the retained recording snapshot before fitting.")
            elif state["fits"] >= state["request"].get("max_fits", 3):
                state.update(status="fit_budget_exhausted", needs="Start a new request to authorize more fits.")
        if slot["active"]:
            fresh = [s for s in samples if s["ordinal"] > state["last_ordinal"]]
            # One newest sample per tick bounds backlog. Skipped samples are reported explicitly.
            if fresh:
                sample = fresh[-1]
                inp = parse_json(self.store.read_record(sample["input"]))
                result = self.service.predict(task.id, inp, sample["input"])
                state.update(last_ordinal=sample["ordinal"], latest=result, predictions=state["predictions"] + 1,
                             skipped_inputs=state.get("skipped_inputs", 0) + len(fresh) - 1)
            if state.get("latest"):
                acquired = state["latest"]["prediction"]["acquisition"]
                age = (time.time_ns() - acquired["time_ns"]) / 1e6 if acquired["clock"] == "UNIX" and task.domain == "physical" else None
                error = acquired["error_ns"]
                live = age is not None and error is not None and age - error / 1e6 >= 0 and age + error / 1e6 <= 5000
                state.update(inference_mode="live" if live else "recorded", last_input_age_ms=age)

    def train(self, sha, state):
        client = self.trainer() if self.trainer else None
        if client is None:
            state.update(training_device=self.service.recorder.device, training_transport="local")
            return self.service.train(sha, {"epochs": 150, "max_seconds": 30.})
        state.update(training_device=client.request("/v1/capabilities")["device"], training_transport="remote")
        transferred = client.request("/v1/datasets/import", self.store.get("dataset", sha))
        if transferred["sha256"] != sha:
            raise ValueError("trainer changed dataset checksum")
        job = client.request("/v1/jobs", {"id": state["id"] + "-" + str(state["fits"]) + "-" + sha[:16],
                                         "dataset_sha256": sha, "options": {"epochs": 150, "max_seconds": 30.}})
        deadline = time.monotonic() + 60
        while job["state"] in ("queued", "running"):
            if self.stopped.wait(.1) or time.monotonic() > deadline:
                raise TimeoutError("trainer polling stopped or exceeded deadline")
            job = client.request("/v1/jobs/" + job["id"])
        if job["state"] != "complete":
            raise ValueError("trainer job did not complete: " + job.get("error", job["state"]))
        candidate = client.artifact("candidate", job["candidate_sha256"])
        return self.service.import_candidate(candidate)

    def run(self):
        while not self.stopped.is_set():
            try:
                self.tick()
            except Exception:
                logging.exception("learning evidence indexing failed")
            self.wake.wait(.5)
            self.wake.clear()
