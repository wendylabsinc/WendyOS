"""Run all six recipes through the real HTTP lifecycle and write reviewable evidence."""

import argparse
from contextlib import ExitStack
from datetime import datetime, timezone
import html
import json
import os
from pathlib import Path
import platform
import time
import uuid

import numpy as np

from .contracts import FAMILIES, SCHEMA, canonical, digest, parse_json
from .dataset import input_record
from .fixtures import TITLES, examples, extract, gate, task
from .local import local_service
from .network import Client, discover, interface_ipv4


def wait_job(client, job, timeout=90.):
    deadline = time.monotonic() + timeout
    while job["state"] in ("queued", "running"):
        if time.monotonic() >= deadline:
            raise TimeoutError("demo training job did not finish within its polling deadline")
        time.sleep(.05)
        job = client.request("/v1/jobs/" + job["id"])
    if job["state"] != "complete":
        raise ValueError("training job " + job["state"] + ": " + job.get("error", "no result"))
    return job["candidate_sha256"]


def expect_rejection(call, message):
    try:
        call()
    except ValueError as error:
        if message not in str(error):
            raise
        return True
    raise AssertionError("operation unexpectedly succeeded: " + message)


def perception_observations(spec, result, run_id):
    """Produce the existing Observation schema with explicit simulated origin.

    At is demo presentation time. The original fixture clock stays in the prediction
    evidence; it is never asserted to be a physical acquisition timestamp.
    """
    prediction = result["prediction"]
    values = prediction["value"]
    if not isinstance(values, list):
        values = [values]
    observations = []
    for i, name in enumerate(spec.outputs):
        value = values[i] if prediction["status"] == "predicted" else "unknown"
        observations.append({"version": 1, "id": f"{run_id}-{spec.family}-{i}",
                             "source": "wendy-learning-demo", "entity": spec.id, "property": name, "origin": "simulated",
                             "value": {"number" if isinstance(value, (int, float)) else "text": value}, "unit": spec.units[i],
                             "at": datetime.now(timezone.utc).isoformat(), "clock_domain": "demo-presentation", "clock_error_ms": 0,
                             "epoch": run_id, "sequence": i + 1, "valid_for_ms": 1000,
                             "quality": "good" if prediction["status"] == "predicted" else "degraded",
                             "uncertain": prediction["status"] != "predicted", "model": spec.family,
                             "model_version": prediction["candidate_sha256"], "context": digest(spec.scope),
                             "evidence": [{"source_id": "learning/predictions", "record_id": result["reference"]["record_id"],
                                           "sha256": result["reference"]["sha256"], "retained": True, "origin": "simulated"}]})
    return observations


def run_family(owner, trainer, family, run_id, directory, interval, room):
    last_write = 0.
    def retain(stream, value):
        nonlocal last_write
        delay = interval - (time.monotonic() - last_write)
        if delay > 0:
            time.sleep(delay)
        result = owner.request("/v1/records", {"stream": stream, "value": value})
        last_write = time.monotonic()
        return result["reference"]

    started = time.monotonic()
    rows, extraction_ms = [], []
    spec, test_input, test_reference = None, None, None
    for split, index, media, target in examples(family):
        acquired = {"clock": "PROCEDURAL_FIXTURE", "epoch": f"{run_id}-{family}-{split}-{index // 8}",
                    "time_ns": index * 1_000_000_000, "error_ns": 0}
        media["acquisition"] = acquired
        media_ref = retain("media", media)
        tick = time.perf_counter_ns()
        values, names, version = extract(family, media)
        extraction_ms.append((time.perf_counter_ns() - tick) / 1e6)
        if spec is None:
            spec = task(family, names, version, run_id, room)
            binding = owner.request("/v1/bind", {"task": spec.document(), "expected_revision": 0})
        inp = input_record(spec, values.tolist(), acquired, [media_ref])
        input_ref = retain("inputs", inp)
        label = {"schema": SCHEMA + ".label", "input": input_ref, "target": target,
                 "method": "simulation", "verified": True, "evidence": []}
        label_ref = retain("labels", label)
        rows.append({"id": f"{split}-{index}", "group": f"{split}-episode-{index // 8}", "split": split,
                     "input": input_ref, "label": label_ref})
        if split == "test":
            test_input, test_reference = inp, input_ref
    prepared_seconds = time.monotonic() - started
    dataset_sha = owner.request("/v1/datasets/materialize", {"task": spec.document(), "examples": rows})["sha256"]
    frozen = owner.artifact("dataset", dataset_sha)
    transfer_started = time.monotonic()
    transferred = trainer.request("/v1/datasets/import", frozen)["sha256"]
    if transferred != dataset_sha:
        raise ValueError("trainer changed the dataset checksum")
    job = trainer.request("/v1/jobs", {"id": f"{run_id}-{family}", "dataset_sha256": dataset_sha,
                                        "options": {"epochs": 150, "max_seconds": 30.}})
    candidate_sha = wait_job(trainer, job)
    candidate = trainer.artifact("candidate", candidate_sha)
    if owner.request("/v1/candidates/import", candidate)["sha256"] != candidate_sha:
        raise ValueError("consumer changed the candidate checksum")
    transfer_train_seconds = time.monotonic() - transfer_started
    active = owner.request("/v1/activate", {"candidate_sha256": candidate_sha,
                                            "expected_revision": binding["revision"], "gate": gate(family)})
    evaluation = owner.artifact("evaluation", active["evaluation"])
    tick = time.monotonic()
    predicted = owner.request("/v1/predict", {"task": spec.id, "input": test_input, "reference": test_reference})
    request_ms = (time.monotonic() - tick) * 1000
    unexpected = dict(test_input, values=(np.asarray(test_input["values"]) + 1e6).tolist(),
                      acquisition={**test_input["acquisition"], "time_ns": 999_000_000_000})
    unusual_ref = retain("inputs", unexpected)
    unusual = owner.request("/v1/predict", {"task": spec.id, "input": unexpected, "reference": unusual_ref})
    expected_status = "anomaly" if family == "normal-operation" else "unknown"
    actual_status = unusual["prediction"]["value"] if family == "normal-operation" else unusual["prediction"]["status"]
    if actual_status != expected_status:
        raise AssertionError("out-of-support example was not rejected or flagged")
    revised = spec.document()
    revised["scope"]["sensor"] = "fixture-sensor-v2"
    changed = owner.request("/v1/bind", {"task": revised, "expected_revision": active["revision"]})
    invalidated = expect_rejection(lambda: owner.request("/v1/predict", {"task": spec.id, "input": test_input,
                                                                         "reference": test_reference}), "no active model")
    incompatible = expect_rejection(lambda: owner.request("/v1/activate", {"candidate_sha256": candidate_sha,
                                                                           "expected_revision": changed["revision"],
                                                                           "gate": gate(family)}), "binding changed")
    # Restore the original demonstration binding, leaving a usable model after the check.
    restored = owner.request("/v1/bind", {"task": spec.document(), "expected_revision": changed["revision"]})
    owner.request("/v1/activate", {"candidate_sha256": candidate_sha, "expected_revision": restored["revision"], "gate": gate(family)})
    output = Path(directory) / family
    output.mkdir()
    for filename, value in (("dataset.json", frozen), ("candidate.json", candidate), ("evaluation.json", evaluation),
                            ("prediction.json", predicted), ("observations.json", perception_observations(spec, predicted, run_id))):
        (output / filename).write_bytes(canonical(value) + b"\n")
    return {"family": family, "title": TITLES[family], "status": "passed", "task": spec.id,
            "dataset_sha256": dataset_sha, "candidate_sha256": candidate_sha, "model_bytes": len(canonical(candidate["model"])),
            "examples": len(rows), "features": len(spec.feature_names), "training_seconds": candidate["model"]["training_seconds"],
            "prepare_seconds": prepared_seconds, "transfer_train_seconds": transfer_train_seconds,
            "feature_p95_ms": float(np.quantile(extraction_ms, .95)), "prediction_request_ms": request_ms,
            "metrics": evaluation["metrics"], "prediction": predicted["prediction"]["value"],
            "unusual_input": actual_status, "context_invalidated": invalidated, "incompatible_model_rejected": incompatible}


def render_report(report):
    cards = []
    escape = html.escape
    for item in report["results"]:
        if item["status"] != "passed":
            content = "<pre>" + escape(item["error"]) + "</pre>"
        else:
            metric = item["metrics"]
            quality = ("RMSE " + ", ".join(f"{v:.6f} m" for v in metric["rmse"])) if "rmse" in metric else f"{metric['accepted_accuracy']:.1%} accepted accuracy"
            content = f"""<dl><dt>Fit</dt><dd>{item['training_seconds']:.3f} s</dd>
            <dt>Prediction p95</dt><dd>{metric['cpu_predict_p95_ms']:.3f} ms</dd>
            <dt>Feature extraction p95</dt><dd>{item['feature_p95_ms']:.3f} ms</dd>
            <dt>Coverage</dt><dd>{metric['coverage']:.1%}</dd><dt>Held-out result</dt><dd>{escape(quality)}</dd>
            <dt>Unusual input</dt><dd>{escape(item['unusual_input'])}</dd></dl>
            <p>Changed sensor binding invalidated the model. Incompatible activation was rejected.</p>
            <details><summary>Evidence and timings</summary><pre>{escape(json.dumps(item, indent=2))}</pre></details>"""
        cards.append(f"<article><small>{escape(item['family'])} · {escape(item['status'])}</small><h2>{escape(TITLES[item['family']])}</h2>{content}</article>")
    return """<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width">
    <title>Wendy ad-hoc learning demo</title><style>
    body{font:16px/1.5 system-ui,sans-serif;background:#f4f4f0;color:#182c28;margin:0;padding:40px}
    main{max-width:1200px;margin:auto}h1{font-size:38px;letter-spacing:-1px;margin-bottom:8px}h2{font-size:21px}
    .grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(320px,1fr));gap:18px;margin-top:28px}
    article{background:white;border:1px solid #d5dfd9;border-radius:12px;padding:24px}small{color:#48685b}
    dl{display:grid;grid-template-columns:1fr 1fr;gap:8px}dd{margin:0;text-align:right;font-variant-numeric:tabular-nums}
    pre{white-space:pre-wrap;overflow-wrap:anywhere;font-size:12px}summary{cursor:pointer}p{max-width:850px}
    </style><main><small>WENDY · LEARNING DEMO</small><h1>Six local learning tasks</h1>
    <p>Procedural sensor fixtures. These results demonstrate the software workflow, not accuracy on physical robots.
    Prediction timings exclude acquisition, feature extraction, network requests and durable recording.</p><p>""" + escape(report["transport"]) + "</p><div class=\"grid\">" + "".join(cards) + "</div></main></html>"


def main(argv=None):
    parser = argparse.ArgumentParser(description="Demonstrate six local learning recipes with explicit simulated evidence")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--owner-url")
    parser.add_argument("--trainer-url")
    parser.add_argument("--trainer-device", help="Exact advertised device identity to discover over Wendy Net")
    parser.add_argument("--interface", default="eth0")
    parser.add_argument("--room-file", type=Path, help="Existing digital twin Room JSON; fixtures remain simulated")
    parser.add_argument("--family", choices=FAMILIES, action="append")
    args = parser.parse_args(argv)
    if (args.trainer_url or args.trainer_device) and not args.owner_url or args.trainer_url and args.trainer_device:
        parser.error("a trainer requires --owner-url; choose either --trainer-url or --trainer-device")
    args.output.mkdir(parents=True, exist_ok=False)
    room = None
    if args.room_file:
        room = parse_json(args.room_file.read_bytes())
        if not isinstance(room.get("site"), dict) or not room["site"].get("id") or not room["site"].get("modelRevision"):
            parser.error("room file must contain site.id and site.modelRevision")
    run_id = uuid.uuid4().hex[:12]
    report = {"schema": SCHEMA + ".demo-report", "run_id": run_id, "domain": "simulation", "results": [],
              "created_at": datetime.now(timezone.utc).isoformat(), "driver_platform": platform.platform()}
    with ExitStack() as stack:
        if args.owner_url:
            owner = Client(args.owner_url, os.environ.get("LEARNING_TOKEN"), timeout=60.)
            trainer_url = args.trainer_url
            if args.trainer_device:
                peers = discover(5., interface_ipv4(args.interface))
                matches = [peer for peer in peers if peer["device_hint"] == args.trainer_device]
                if len(matches) != 1:
                    raise ValueError("expected exactly one matching trainer service; discovery hints do not authorize a peer")
                trainer_url = matches[0]["url"]
                report["discovered_trainer"] = matches[0]
            trainer = Client(trainer_url, os.environ.get("LEARNING_PEER_TOKEN"), timeout=60.) if trainer_url else owner
            report["transport"] = "Wendy Data durable Agent sockets; HTTP between configured services" + (" discovered through Wendy Net" if args.trainer_device else "")
            interval = .01
        else:
            owner = stack.enter_context(local_service(args.output / "consumer", "local-demo-consumer"))
            trainer = stack.enter_context(local_service(args.output / "trainer", "local-demo-trainer"))
            report["transport"] = "Two loopback HTTP services with fsynced local .wdr files. No Agent or Wendy Net transport is exercised."
            interval = 0.
        report["consumer"] = owner.request("/v1/capabilities")
        report["trainer"] = trainer.request("/v1/capabilities")
        if args.trainer_device and report["trainer"]["device"] != args.trainer_device:
            raise ValueError("trainer capability identity differs from requested device")
        for family in args.family or FAMILIES:
            print(f"{family}: recording, training and validating", flush=True)
            try:
                result = run_family(owner, trainer, family, run_id, args.output, interval, room)
            except Exception as error:
                result = {"family": family, "status": "failed", "error": str(error)}
            report["results"].append(result)
            (args.output / "report.json").write_bytes(canonical(report) + b"\n")
            (args.output / "report.html").write_text(render_report(report))
            if result["status"] == "passed":
                print(f"  passed: fit {result['training_seconds']:.3f}s; predict p95 {result['metrics']['cpu_predict_p95_ms']:.3f}ms", flush=True)
            else:
                print("  FAILED: " + result["error"], flush=True)
    print(f"Report: {args.output / 'report.html'}", flush=True)
    return 0 if all(row["status"] == "passed" for row in report["results"]) else 1


if __name__ == "__main__":
    raise SystemExit(main())
