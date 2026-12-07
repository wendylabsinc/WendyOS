"""Learning lifecycle with durable evidence and independently checked activation."""

import base64
import threading
import time

from .contracts import CLASSIFIERS, SCHEMA, Task, canonical, digest, exact_fields, number
from .dataset import Dataset, materialize, parse_input
from .recipes import Predictor, evaluate, train_and_evaluate
from .store import Conflict


def check_gate(task, metrics, gate):
    exact_fields(gate, ("min_samples", "min_groups", "min_coverage", "max_latency_ms"),
                 ("min_accuracy", "max_false_positive_rate", "max_false_alarm_rate", "max_miss_rate", "max_rmse"))
    for key in ("min_samples", "min_groups"):
        if type(gate[key]) is not int or gate[key] < (4 if key == "min_samples" else 2):
            raise ValueError("activation requires at least four test examples and two independent groups")
    number(gate["min_coverage"], "minimum coverage", .01, 1.)
    number(gate["max_latency_ms"], "maximum latency", .001, 60000.)
    reasons = []
    for actual, expected, key in ((metrics["samples"], gate["min_samples"], "samples"),
                                  (metrics["groups"], gate["min_groups"], "groups"),
                                  (metrics["coverage"], gate["min_coverage"], "coverage")):
        if actual < expected:
            reasons.append(key)
    if metrics["cpu_predict_p95_ms"] > gate["max_latency_ms"]:
        reasons.append("latency")
    if task.family == "local-dynamics":
        limits = gate.get("max_rmse")
        if not isinstance(limits, list) or len(limits) != len(task.outputs):
            raise ValueError("local-dynamics activation requires error limits in each output's units")
        for actual, limit in zip(metrics["rmse"], limits):
            number(limit, "RMSE limit", 0., 1e12)
            if actual > limit:
                reasons.append("rmse")
    elif task.family == "normal-operation":
        for metric, field in (("false_alarm_rate", "max_false_alarm_rate"), ("miss_rate", "max_miss_rate")):
            limit = gate.get(field)
            number(limit, field, 0., 1.)
            if metrics[metric] is None or metrics[metric] > limit:
                reasons.append(metric)
    else:
        number(gate.get("min_accuracy"), "minimum accuracy", .01, 1.)
        if task.family in CLASSIFIERS and any(value is None or value < gate["min_coverage"]
                                              for value in metrics["class_coverage"].values()):
            reasons.append("class_coverage")
        if metrics["accepted_accuracy"] is None or metrics["accepted_accuracy"] < gate["min_accuracy"]:
            reasons.append("accuracy")
        if task.positive_class:
            number(gate.get("max_false_positive_rate"), "maximum false-positive rate", 0., 1.)
            if metrics.get("false_positive_rate") is None or metrics["false_positive_rate"] > gate["max_false_positive_rate"]:
                reasons.append("false_positive_rate")
    return reasons


class LearningService:
    def __init__(self, store, recorder):
        self.store, self.recorder = store, recorder
        self.training_lock = threading.Lock()
        self.runtime_lock = threading.RLock()
        self.predictors = {}

    def record(self, stream, value, **options):
        reference, payload = self.recorder.record(stream, value, **options)
        self.store.put_records([(reference, payload)])
        return reference

    def bind(self, document, expected_revision):
        task = Task.parse(document)
        with self.runtime_lock:
            self.record("lifecycle", {"schema": SCHEMA + ".binding-intent", "task": document,
                                      "expected_revision": expected_revision})
            result = self.store.bind(task, expected_revision)
            self.predictors.pop(task.id, None)
            return result

    def materialize(self, task_document, examples):
        dataset = materialize(Task.parse(task_document), examples, self.store.read_record)
        sha = self.store.put("dataset", dataset.document)
        self.record("lifecycle", {"schema": SCHEMA + ".dataset-ready", "dataset_sha256": sha,
                                  "task": dataset.task.id, "examples": len(examples)})
        return sha

    def import_dataset(self, document):
        dataset = Dataset.load(document)
        refs = [(row["reference"], base64.b64decode(row["payload_base64"], validate=True))
                for row in dataset.document["records"]]
        self.store.put_records(refs)
        return self.store.put("dataset", dataset.document)

    def train(self, dataset_sha, options=None):
        if not self.training_lock.acquire(blocking=False):
            raise Conflict("another training job is running")
        try:
            data = Dataset.load(self.store.get("dataset", dataset_sha))
            self.record("lifecycle", {"schema": SCHEMA + ".training-started", "dataset_sha256": dataset_sha,
                                      "options": options or {}})
            candidate = train_and_evaluate(data, **(options or {}))
            sha = self.store.put("candidate", candidate)
            self.record("lifecycle", {"schema": SCHEMA + ".candidate-ready", "candidate_sha256": sha,
                                      "dataset_sha256": dataset_sha, "test": candidate["test"]})
            return sha
        finally:
            self.training_lock.release()

    def import_candidate(self, document):
        exact_fields(document, ("schema", "model", "model_sha256", "validation", "test"))
        if document["schema"] != SCHEMA + ".candidate" or digest(document["model"]) != document["model_sha256"]:
            raise ValueError("candidate checksum/schema mismatch")
        Predictor(document["model"])
        # Remote reports are retained as reports; activation independently replays local evidence.
        return self.store.put("candidate", document)

    def activate(self, candidate_sha, expected_revision, gate):
        candidate = self.store.get("candidate", candidate_sha)
        predictor = Predictor(candidate["model"])
        data = Dataset.load(self.store.get("dataset", candidate["model"]["dataset_sha256"]))
        if data.task.document() != predictor.task.document():
            raise ValueError("candidate and dataset task contracts differ")
        metrics = evaluate(candidate["model"], data.batches["test"])
        failures = check_gate(predictor.task, metrics, gate)
        evaluation = {"schema": SCHEMA + ".evaluation", "candidate_sha256": candidate_sha,
                      "dataset_sha256": data.sha256, "gate": gate, "metrics": metrics, "failures": failures}
        evaluation_sha = self.store.put("evaluation", evaluation)
        if failures:
            self.record("lifecycle", {"schema": SCHEMA + ".activation-rejected", "evaluation_sha256": evaluation_sha})
            raise ValueError("candidate failed activation: " + ", ".join(failures))
        with self.runtime_lock:
            current = self.store.slot(predictor.task.id)
            if current is None or current["revision"] != expected_revision or current["task"] != predictor.task.document():
                raise Conflict("binding changed; read it before activating")
            receipt = self.record("lifecycle", {"schema": SCHEMA + ".activation-intent", "task": predictor.task.id,
                                                "candidate_sha256": candidate_sha, "evaluation_sha256": evaluation_sha,
                                                "expected_revision": expected_revision})
            state = self.store.activate(predictor.task, candidate_sha, evaluation_sha, expected_revision, receipt)
            self.predictors[predictor.task.id] = (candidate_sha, predictor)
            return state

    def predict(self, task_id, input_, input_ref):
        # The retained input must be exactly the bytes scored, including its scope and timestamp.
        if self.store.read_record(input_ref) != canonical(input_):
            raise ValueError("prediction input is not the retained record")
        with self.runtime_lock:
            state = self.store.slot(task_id)
            if state is None or not state["active"]:
                raise ValueError("task has no active model")
            key = state["active"]
            cached = self.predictors.get(task_id)
            if not cached or cached[0] != key:
                candidate = self.store.get("candidate", key)
                cached = (key, Predictor(candidate["model"]))
                self.predictors[task_id] = cached
            predictor = cached[1]
            values = parse_input(input_, predictor.task)
            start = time.perf_counter_ns()
            prediction = predictor.predict(values)
            prediction.update(schema=SCHEMA + ".prediction", task=task_id, candidate_sha256=key,
                              activation_revision=state["revision"], input=input_ref,
                              acquisition=input_["acquisition"], domain=input_["domain"],
                              scope=input_["scope"], latency_ms=(time.perf_counter_ns() - start) / 1e6)
            ref = self.record("predictions", prediction, uncertainty=prediction["uncertainty"])
            return {"prediction": prediction, "reference": ref}
