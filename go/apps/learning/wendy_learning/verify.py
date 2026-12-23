"""Verify a demo report against independently exported Wendy Data journals."""

import argparse
from pathlib import Path

from .contracts import canonical, parse_json, reference_key
from .recording import protocol, read_export


def verify(report, directory, device):
    pb, records, counts = protocol(), {}, {}
    for stream in ("inputs", "labels", "media", "predictions", "lifecycle"):
        count = 0
        with (Path(directory) / (stream + ".wdr")).open("rb") as source:
            for ref, raw, stored in read_export(source, device, pb):
                if ref["app"] != "dev.wendy.learning" or ref["service"] or ref["stream"] != stream:
                    raise ValueError("export contains a different app or stream")
                key = reference_key(ref)
                if key in records and records[key][:2] != (ref, raw):
                    raise ValueError("export contains conflicting record identities")
                records[key] = (ref, raw, stored)
                count += 1
        counts[stream] = count

    def resolve(ref):
        retained = records.get(reference_key(ref))
        if retained is None or retained[0] != ref:
            raise ValueError("prediction or label references unavailable evidence")
        return parse_json(retained[1])

    tasks = {row["task"]: row for row in report["results"] if row["status"] == "passed"}
    if not tasks or len(tasks) != len(report["results"]):
        raise ValueError("report must contain successful tasks")
    predictions = {key: 0 for key in tasks}
    labels = 0
    for ref, raw, stored in records.values():
        value = parse_json(raw)
        if ref["stream"] == "predictions" and value["task"] in tasks:
            row = tasks[value["task"]]
            if value["candidate_sha256"] != row["candidate_sha256"] or value["domain"] != "simulation":
                raise ValueError("retained prediction differs from the reported candidate or domain")
            if not stored.record.HasField("uncertainty") or abs(stored.record.uncertainty - value["uncertainty"]) > 1e-6:
                raise ValueError("Wendy Data prediction envelope lost uncertainty")
            inp = resolve(value["input"])
            if inp["acquisition"] != value["acquisition"] or inp["scope"] != value["scope"]:
                raise ValueError("prediction acquisition or scope differs from its retained input")
            for media in inp["evidence"]:
                resolve(media)
            predictions[value["task"]] += 1
        elif ref["stream"] == "labels":
            inp = resolve(value["input"])
            if inp["acquisition"]["epoch"].startswith(report["run_id"] + "-"):
                if inp["domain"] != "simulation" or value["method"] != "simulation" or value["verified"] is not True:
                    raise ValueError("fixture labels have incorrect provenance")
                for media in inp["evidence"]:
                    resolve(media)
                labels += 1
    if any(n != 2 for n in predictions.values()) or labels != sum(row["examples"] for row in tasks.values()):
        raise ValueError("exports do not contain all reported demo examples and predictions")
    return {"status": "verified", "run_id": report["run_id"], "device": device,
            "export_records": counts, "matched_predictions": sum(predictions.values()), "matched_labels": labels,
            "checks": ["CRC32C framing", "source-scoped payload hashes", "prediction input and media joins",
                       "candidate identity", "simulation provenance", "uncertainty envelope"]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--exports", type=Path, required=True)
    parser.add_argument("--device", required=True, help="LEARNING_DEVICE identity used by the exported app")
    args = parser.parse_args()
    result = verify(parse_json(args.report.read_bytes()), args.exports, args.device)
    print(canonical(result).decode())


if __name__ == "__main__":
    main()
