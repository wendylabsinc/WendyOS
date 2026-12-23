"""Index retained learning records and adapt Wendy perception evidence automatically."""

from datetime import datetime

from .contracts import SCHEMA, Task, acquisition, digest, parse_json
from .dataset import input_record, parse_input, parse_label
from .features import image_descriptor, acoustic_descriptor


def signature(task):
    value = task.document()
    value.pop("id")
    return digest(value)


def sample_key(ref):
    return digest(ref)


def register(service, document, name=None):
    task = Task.parse(document)
    if task.id.startswith("learn/"):
        return None
    source = {"id": task.id, "name": name or task.id, "task": task.document(), "signature": signature(task)}
    old = service.store.automatic_get("source", source["id"])
    if old and old["signature"] == source["signature"]:
        source["name"] = name or old["name"]
    service.store.automatic_put("source", source["id"], source)
    return source


class Indexer:
    def __init__(self, service):
        self.service = service
        self.store = service.store

    def step(self):
        # Existing bindings also make the earlier six-family demo discoverable.
        for state in self.store.inventory()["tasks"]:
            register(self.service, state["task"])
        state = self.store.automatic_get("cursor", "index") or {"after": 0}
        version = digest(self.store.automatic_list("source"))
        if state.get("version") != version:
            state["rescan"] = True
        bindings = self.store.automatic_get("cursor", "bindings") or {}
        for ordinal, ref, raw in self.store.record_rows(state["after"]):
            try:
                value = parse_json(raw)
            except (ValueError, UnicodeError):
                value = None  # JPEG/WAV bytes are reached through observation evidence.
            try:
                if not isinstance(value, dict):
                    value = {}
                schema = value.get("schema")
                if schema == SCHEMA + ".binding-intent" and isinstance(value.get("task"), dict):
                    task_id = value["task"].get("id", "")
                    if not self.store.slot(task_id) and ordinal > bindings.get(task_id, 0):
                        register(self.service, value["task"])
                        bindings[task_id] = ordinal
                        self.store.automatic_put("cursor", "bindings", bindings)
                elif schema == SCHEMA + ".input":
                    self.input(ordinal, ref, value)
                elif schema == SCHEMA + ".label":
                    self.label(ref, value)
                elif value.get("version") == 1 and all(k in value for k in ("source", "entity", "property", "origin", "at", "value")):
                    self.perception(ref, value)
            except (ValueError, KeyError, TypeError, OverflowError) as error:
                self.store.automatic_put("cursor", "rejected-record", {"reference": ref, "error": str(error)[:256]})
            state.update(after=ordinal, version=version)
            self.store.automatic_put("cursor", "index", state)
        # Finish a pass before revisiting earlier inputs for newly discovered contracts.
        if state["after"] >= self.store.record_cursor() and state.get("rescan"):
            self.store.automatic_put("cursor", "index", {"after": 0, "version": version, "rescan": False})
        # Revisit unresolved observations when their media arrives in a later export.
        pending = self.store.automatic_get("cursor", "pending-media") or {"references": []}
        for ref in list(pending["references"]):
            try:
                self.perception(ref, parse_json(self.store.read_record(ref)))
            except (ValueError, KeyError, TypeError, OverflowError):
                continue
        pending_labels = self.store.automatic_get("cursor", "pending-labels") or {}
        for key, ref in list(pending_labels.items()):
            if self.label(ref, parse_json(self.store.read_record(ref))):
                pending_labels.pop(key, None)
        self.store.automatic_put("cursor", "pending-labels", pending_labels)
        return state["after"] >= self.store.record_cursor()

    def input(self, ordinal, ref, value):
        for source in self.store.automatic_list("source"):
            task = Task.parse(source["task"])
            try:
                parse_input(value, task)
            except ValueError:
                continue
            acquired = value["acquisition"]
            group = digest([acquired["clock"], acquired["epoch"], acquired["time_ns"] // 30_000_000_000])
            self.store.index_sample(sample_key(ref), source["id"], source["signature"], ordinal,
                                    {"input": ref, "group": group, "acquisition": acquired})
            break

    def label(self, ref, value):
        try:
            inp = parse_json(self.store.read_record(value["input"]))
        except (ValueError, KeyError):
            pending = self.store.automatic_get("cursor", "pending-labels") or {}
            if len(pending) < 256:
                pending[sample_key(ref)] = ref
                self.store.automatic_put("cursor", "pending-labels", pending)
            return False
        for source in self.store.automatic_list("source"):
            task = Task.parse(source["task"])
            try:
                x = parse_input(inp, task)
                parse_label(value, task, value["input"], len(x) if task.family == "room-localization" else None)
                for evidence in value["evidence"]:
                    self.store.read_record(evidence)
            except ValueError:
                continue
            self.store.index_label(sample_key(value["input"]), {"reference": ref, "target": value["target"]})
            return True

    def perception(self, ref, value):
        if value.get("quality") != "good" or value["origin"] in ("replayed", "authored"):
            return
        domain = "simulation" if value["origin"] == "simulated" else "physical"
        leaf_origins = {e.get("origin") for e in value.get("evidence", [])}
        if "simulated" in leaf_origins:
            domain = "simulation"
        if "replayed" in leaf_origins:
            return
        clock = value.get("clock_domain") or "UNKNOWN"
        acquired = {"clock": "UNIX" if clock.upper() == "UNIX" else clock, "epoch": value["epoch"],
                    "time_ns": int(datetime.fromisoformat(value["at"].replace("Z", "+00:00")).timestamp() * 1e9),
                    "error_ns": round(value["clock_error_ms"] * 1e6) if value.get("clock_error_ms") is not None else None}
        acquisition(acquired)
        base_scope = {"device": ref["device"], "app": ref["app"], "source": value["source"], "entity": value["entity"],
                      "sensor_epoch": value["epoch"], "context": value.get("context") or "default"}
        readings = []
        missing = False
        for evidence in value.get("evidence", []):
            kind = next((k for k in ("frames", "audio") if evidence.get("source_id") == f"app:{ref['app']}/{k}"), None)
            if not kind or not evidence.get("retained") or evidence.get("record_id") != evidence.get("sha256"):
                continue
            media_ref = {**ref, "stream": kind, "record_id": evidence["record_id"], "sha256": evidence["sha256"]}
            try:
                media = self.store.read_record(media_ref)
            except ValueError:
                missing = True
                continue
            values, names, version = image_descriptor(media) if kind == "frames" else acoustic_descriptor(media)
            family = "object-state" if kind == "frames" else "acoustic-state"
            readings.append((family, values.tolist(), names, version, [media_ref], {}))
        if "number" in value["value"] and value["origin"] in ("measured", "simulated"):
            readings.append(("normal-operation", [value["value"]["number"]], [value["property"]],
                             "wendy.perception.numeric.v1/" + digest([value["property"], value.get("unit", "")]),
                             [ref], {"property": value["property"], "unit": value.get("unit") or "dimensionless"}))
        for family, values, names, version, evidence, extra in readings:
            identity = "perception/" + digest([ref["device"], ref["app"], value["source"], value["entity"], family, extra, domain])[:24]
            latest = self.store.automatic_get("cursor", "perception-latest") or {}
            if acquired["time_ns"] < latest.get(identity, 0):
                # Historical samples may train the current binding, but cannot restore an older context.
                current = self.store.automatic_get("source", identity)
                if current and current["task"]["scope"] != {**base_scope, **extra}:
                    continue
            classes = ["open", "closed"] if family == "object-state" else ["idle", "running"] if family == "acoustic-state" else []
            task = Task.parse({"schema": SCHEMA, "id": identity, "family": family, "feature_names": names,
                               "feature_version": version, "outputs": ["state"], "units": [""], "classes": classes,
                               "scope": {**base_scope, **extra}, "domain": domain,
                               **({"positive_class": classes[-1]} if classes else {})})
            register(self.service, task.document(), f"{value['entity']} {value['source']} {extra.get('property', family)}")
            latest[identity] = max(latest.get(identity, 0), acquired["time_ns"])
            self.store.automatic_put("cursor", "perception-latest", latest)
            inp = input_record(task, values, acquired, evidence)
            input_ref = self.service.record("inputs", inp)
            # Only explicit accepted-normal measurements teach a normal baseline.
            # Vision/audio hypotheses never become their own labels.
            if family == "normal-operation" and value.get("learn_normal") is True and not value.get("uncertain", False):
                self.service.record("labels", {"schema": SCHEMA + ".label", "input": input_ref, "target": "normal",
                                                "method": "simulation" if domain == "simulation" else "instrument",
                                                "verified": True, "evidence": [ref]})
        pending = self.store.automatic_get("cursor", "pending-media") or {"references": []}
        refs = {digest(item): item for item in pending["references"]}
        if missing and len(refs) < 64:
            refs[digest(ref)] = ref
        elif not missing:
            refs.pop(digest(ref), None)
        self.store.automatic_put("cursor", "pending-media", {"references": list(refs.values())})

    def rescan(self):
        self.store.automatic_put("cursor", "index", {"after": 0})
