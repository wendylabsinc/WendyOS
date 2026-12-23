"""Versioned learning contracts shared by training, transfer, and execution."""

from dataclasses import dataclass
import hashlib
import json
import math
import re

import numpy as np


SCHEMA = "wendy.learning.v1"
FAMILIES = ("room-localization", "object-state", "acoustic-state",
            "normal-operation", "local-dynamics", "contact-state")
CLASSIFIERS = {"object-state", "acoustic-state", "contact-state"}
SPLITS = ("train", "validation", "calibration", "test")
MAX_FEATURES = 512
MAX_SAMPLES = 20000
MAX_CANDIDATES = 64
MAX_DOCUMENT = 64 * 1024 * 1024
ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}\Z")
DIGEST = re.compile(r"[a-f0-9]{64}\Z")


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"),
                      ensure_ascii=True, allow_nan=False).encode()


def digest(value):
    return hashlib.sha256(canonical(value)).hexdigest()


def identifier(value, name="identifier"):
    if not isinstance(value, str) or not ID.fullmatch(value):
        raise ValueError(f"invalid {name}")
    return value


def number(value, name, low, high):
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value) or not low <= value <= high:
        raise ValueError(f"{name} must be finite and in [{low}, {high}]")
    return value


def exact_fields(value, required, optional=()):
    if not isinstance(value, dict) or set(value) - set(required) - set(optional) or set(required) - set(value):
        raise ValueError("unexpected or missing contract fields")


def vector(value, length=None, limit=MAX_FEATURES):
    if not isinstance(value, list) or not 1 <= len(value) <= limit or length is not None and len(value) != length:
        raise ValueError("invalid vector dimension")
    return np.array([number(x, "vector element", -1e12, 1e12) for x in value], dtype=np.float64)


def string_list(value, name, limit):
    if not isinstance(value, list) or not 1 <= len(value) <= limit:
        raise ValueError(f"invalid {name}")
    if any(not isinstance(x, str) or not x or len(x) > 128 for x in value) or len(set(value)) != len(value):
        raise ValueError(f"{name} must contain distinct nonempty strings")
    return tuple(value)


def dependencies(value):
    if not isinstance(value, dict) or not 1 <= len(value) <= 32:
        raise ValueError("scope requires 1..32 named dependencies")
    for key, revision in value.items():
        identifier(key, "dependency")
        if not isinstance(revision, str) or not revision or len(revision) > 256:
            raise ValueError("dependency requires an exact bounded revision")
    return dict(value)


@dataclass(frozen=True)
class Task:
    id: str
    family: str
    feature_names: tuple
    feature_version: str
    outputs: tuple
    units: tuple
    classes: tuple
    scope: dict
    domain: str
    positive_class: str | None

    @classmethod
    def parse(cls, raw):
        exact_fields(raw, ("schema", "id", "family", "feature_names", "feature_version", "outputs",
                           "units", "classes", "scope", "domain"), ("positive_class",))
        if raw["schema"] != SCHEMA or raw["family"] not in FAMILIES or raw["domain"] not in ("physical", "simulation"):
            raise ValueError("unsupported task schema, family, or execution domain")
        names = string_list(raw["feature_names"], "feature_names", MAX_FEATURES)
        outputs = string_list(raw["outputs"], "outputs", 32)
        units = raw["units"]
        if not isinstance(units, list) or len(units) != len(outputs) or any(not isinstance(x, str) or len(x) > 32 for x in units):
            raise ValueError("each output requires its unit, using an empty string for categories")
        classes = ()
        if raw["family"] in CLASSIFIERS:
            classes = string_list(raw["classes"], "classes", 32)
            if len(classes) < 2 or len(outputs) != 1:
                raise ValueError("classification requires at least two classes and one output")
        elif raw["classes"] != []:
            raise ValueError("only classification tasks declare classes")
        if raw["family"] in ("room-localization", "normal-operation") and len(outputs) != 1:
            raise ValueError("scoring tasks have one output")
        positive = raw.get("positive_class")
        if positive is not None and positive not in classes:
            raise ValueError("positive_class must be in the class vocabulary")
        return cls(identifier(raw["id"], "task id"), raw["family"], names,
                   identifier(raw["feature_version"], "feature version"), outputs, tuple(units), classes,
                   dependencies(raw["scope"]), raw["domain"], positive)

    def document(self):
        result = {"schema": SCHEMA, "id": self.id, "family": self.family,
                  "feature_names": list(self.feature_names), "feature_version": self.feature_version,
                  "outputs": list(self.outputs), "units": list(self.units), "classes": list(self.classes),
                  "scope": dict(self.scope), "domain": self.domain}
        if self.positive_class is not None:
            result["positive_class"] = self.positive_class
        return result

    def check_context(self, context, feature_version, domain):
        if feature_version != self.feature_version or domain != self.domain:
            raise ValueError("feature version or execution domain changed")
        current = dependencies(context)
        if any(current.get(key) != value for key, value in self.scope.items()):
            raise ValueError("model context changed; revalidation is required")


def evidence_reference(raw):
    exact_fields(raw, ("device", "app", "service", "stream", "record_id", "sha256"))
    for name in ("device", "app", "stream", "record_id"):
        identifier(raw[name], name)
    if raw["service"] != "":
        identifier(raw["service"], "service")
    if not isinstance(raw["sha256"], str) or not DIGEST.fullmatch(raw["sha256"]):
        raise ValueError("evidence requires a SHA-256 digest")
    return dict(raw)


def reference_key(ref):
    evidence_reference(ref)
    return tuple(ref[key] for key in ("device", "app", "service", "stream", "record_id"))


def acquisition(raw):
    exact_fields(raw, ("clock", "epoch", "time_ns", "error_ns"))
    identifier(raw["clock"], "clock")
    identifier(raw["epoch"], "clock epoch")
    if type(raw["time_ns"]) is not int or not 0 <= raw["time_ns"] <= 2**63 - 1:
        raise ValueError("invalid acquisition time")
    if raw["error_ns"] is not None and (type(raw["error_ns"]) is not int or not 0 <= raw["error_ns"] <= 86400 * 10**9):
        raise ValueError("invalid clock error bound")
    return dict(raw)


def parse_json(raw, max_bytes=MAX_DOCUMENT):
    if len(raw) > max_bytes:
        raise ValueError("document exceeds byte budget")
    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                raise ValueError("duplicate JSON field")
            result[key] = value
        return result
    def reject(value):
        raise ValueError(f"non-finite JSON value {value}")
    return json.loads(raw, object_pairs_hook=unique, parse_constant=reject)
