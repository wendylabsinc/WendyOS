"""Freeze retained inputs and labels into a self-contained, checksummed dataset."""

import base64
from dataclasses import dataclass
import hashlib

import numpy as np

from .contracts import (CLASSIFIERS, MAX_CANDIDATES, MAX_DOCUMENT, MAX_SAMPLES, SCHEMA,
                        SPLITS, Task, acquisition, canonical, digest, evidence_reference,
                        exact_fields, identifier, parse_json, reference_key, vector)


def input_record(task, values, acquired, evidence=()):
    raw = {"schema": SCHEMA + ".input", "feature_version": task.feature_version,
           "domain": task.domain, "scope": task.scope, "acquisition": acquired,
           "values": values, "evidence": list(evidence)}
    parse_input(raw, task)
    return raw


def parse_input(raw, task):
    exact_fields(raw, ("schema", "feature_version", "domain", "scope", "acquisition", "values", "evidence"))
    if raw["schema"] != SCHEMA + ".input":
        raise ValueError("unsupported input schema")
    task.check_context(raw["scope"], raw["feature_version"], raw["domain"])
    acquisition(raw["acquisition"])
    if not isinstance(raw["evidence"], list) or len(raw["evidence"]) > 32:
        raise ValueError("input evidence exceeds reference budget")
    for ref in raw["evidence"]:
        evidence_reference(ref)
    if task.family == "room-localization":
        rows = raw["values"]
        if not isinstance(rows, list) or not 2 <= len(rows) <= MAX_CANDIDATES:
            raise ValueError("localization requires 2..64 candidate feature vectors")
        return np.stack([vector(row, len(task.feature_names)) for row in rows])
    return vector(raw["values"], len(task.feature_names))


def parse_label(raw, task, input_ref, candidates=None):
    exact_fields(raw, ("schema", "input", "target", "method", "verified", "evidence"))
    if raw["schema"] != SCHEMA + ".label" or evidence_reference(raw["input"]) != input_ref:
        raise ValueError("label does not refer to this exact input")
    if raw["method"] not in ("operator", "instrument", "teacher", "simulation") or type(raw["verified"]) is not bool:
        raise ValueError("label requires its method and verification state")
    if not raw["verified"]:
        raise ValueError("unverified labels cannot train or validate an active model")
    if raw["method"] == "simulation" and task.domain != "simulation":
        raise ValueError("simulation labels cannot establish physical validation")
    if not isinstance(raw["evidence"], list) or len(raw["evidence"]) > 32:
        raise ValueError("label evidence exceeds reference budget")
    for ref in raw["evidence"]:
        evidence_reference(ref)
    if raw["method"] in ("instrument", "teacher") and not raw["evidence"]:
        raise ValueError("instrument and teacher labels require retained supporting evidence")
    value = raw["target"]
    if task.family in CLASSIFIERS:
        if value not in task.classes:
            raise ValueError("label is outside the task vocabulary")
        return task.classes.index(value)
    if task.family == "normal-operation":
        if value not in ("normal", "anomaly"):
            raise ValueError("normal-operation label must be normal or anomaly")
        return value == "anomaly"
    if task.family == "room-localization":
        if not isinstance(value, list) or len(value) != candidates or any(type(x) is not bool for x in value):
            raise ValueError("localization labels must identify matching candidates")
        return np.asarray(value, dtype=bool)
    return vector(value, len(task.outputs), limit=32)


@dataclass
class Batch:
    x: list
    y: list
    groups: list
    ids: list


@dataclass
class Dataset:
    task: Task
    document: dict
    sha256: str
    batches: dict

    @classmethod
    def load(cls, raw):
        document = parse_json(raw) if isinstance(raw, (str, bytes)) else parse_json(canonical(raw))
        exact_fields(document, ("schema", "task", "examples", "records"))
        if document["schema"] != SCHEMA + ".dataset":
            raise ValueError("unsupported dataset schema")
        task = Task.parse(document["task"])
        examples, records = document["examples"], document["records"]
        if not isinstance(examples, list) or not 4 <= len(examples) <= MAX_SAMPLES:
            raise ValueError("dataset requires 4..20000 examples")
        if not isinstance(records, list) or not 1 <= len(records) <= MAX_SAMPLES * 8:
            raise ValueError("dataset record budget exceeded")
        payloads = {}
        for record in records:
            exact_fields(record, ("reference", "payload_base64"))
            ref = evidence_reference(record["reference"])
            payload = base64.b64decode(record["payload_base64"], validate=True)
            if not payload or len(payload) > 1024 * 1024 or hashlib.sha256(payload).hexdigest() != ref["sha256"]:
                raise ValueError("retained record checksum or size mismatch")
            key = reference_key(ref)
            if key in payloads:
                raise ValueError("duplicate retained record identity")
            payloads[key] = (ref, payload)

        used = set()
        def resolve(ref):
            key = reference_key(ref)
            if key not in payloads or payloads[key][0] != ref:
                raise ValueError("dataset references unavailable or changed evidence")
            used.add(key)
            return payloads[key][1]

        batches = {name: Batch([], [], [], []) for name in SPLITS}
        groups, inputs, ids = {}, set(), set()
        for example in examples:
            exact_fields(example, ("id", "group", "split", "input", "label"))
            sample_id = identifier(example["id"], "example id")
            group = identifier(example["group"], "episode or spatial group")
            split = example["split"]
            if split not in SPLITS or sample_id in ids or groups.get(group, split) != split:
                raise ValueError("duplicate example, invalid split, or group leakage")
            ids.add(sample_id)
            groups[group] = split
            ref = evidence_reference(example["input"])
            key = reference_key(ref)
            if key in inputs:
                raise ValueError("an input can appear only once in a dataset")
            inputs.add(key)
            input_ = parse_json(resolve(ref))
            x = parse_input(input_, task)
            label = parse_json(resolve(example["label"]))
            y = parse_label(label, task, ref, len(x) if task.family == "room-localization" else None)
            for evidence in input_["evidence"] + label["evidence"]:
                resolve(evidence)
            if task.family == "normal-operation" and split == "train" and y:
                raise ValueError("normal-operation fitting accepts only approved normal examples")
            batch = batches[split]
            batch.x.append(x)
            batch.y.append(y)
            batch.groups.append(group)
            batch.ids.append(sample_id)
        if any(not batch.x for batch in batches.values()):
            raise ValueError("train, validation, calibration, and test groups are required")
        if len(used) != len(payloads):
            raise ValueError("dataset contains unreferenced records")
        if task.family in CLASSIFIERS and set(batches["train"].y) != set(range(len(task.classes))):
            raise ValueError("training examples must cover every declared class")
        return cls(task, document, digest(document), batches)


def materialize(task, examples, read_record):
    """Resolve exact source-scoped records before publishing an immutable dataset.

    read_record must return retained payload bytes for the supplied reference.
    Neither an old recording receipt nor a model-input ledger is a payload.
    """
    refs = {}
    payloads = {}
    def fetch(ref):
        evidence_reference(ref)
        key = reference_key(ref)
        if key in refs:
            if refs[key] != ref:
                raise ValueError("record identity reused with different content")
            return payloads[key]
        raw = read_record(ref)
        if not isinstance(raw, bytes) or not raw or len(raw) > 1024 * 1024 or hashlib.sha256(raw).hexdigest() != ref["sha256"]:
            raise ValueError("retained evidence missing or corrupt")
        refs[key], payloads[key] = dict(ref), raw
        return raw
    for example in examples:
        for role in ("input", "label"):
            raw = parse_json(fetch(example[role]))
            for ref in raw.get("evidence", []):
                fetch(ref)
    document = {"schema": SCHEMA + ".dataset", "task": task.document(), "examples": examples,
                "records": [{"reference": refs[key], "payload_base64": base64.b64encode(payloads[key]).decode()}
                            for key in sorted(refs)]}
    encoded = canonical(document)
    if len(encoded) > MAX_DOCUMENT:
        raise ValueError("materialized dataset exceeds byte budget")
    return Dataset.load(encoded)
