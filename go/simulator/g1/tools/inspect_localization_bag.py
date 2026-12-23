"""Inspect captured ROS payloads, not the agent manifest's source counters.

Requires rosbags. Reports acquisition-header timestamps separately from bag
receipt timestamps and measures nearest ground-truth alignment without
pretending independently sampled sensors had simultaneous exposures.
"""
import argparse
import bisect
import json
from pathlib import Path
import sqlite3

from rosbags.typesys import Stores, get_typestore


def inspect(path):
    store = get_typestore(Stores.ROS2_HUMBLE)
    timestamps, receipt_delays, report, epochs = {}, {}, {}, set()
    with sqlite3.connect(Path(path).resolve().as_uri() + "?mode=ro", uri=True) as db:
        topics = dict((i, (name, typ)) for i, name, typ in db.execute("select id,name,type from topics"))
        for topic_id, receipt, raw in db.execute("select topic_id,timestamp,data from messages order by timestamp,id"):
            name, typ = topics[topic_id]
            report.setdefault(name, {"messages": 0})["messages"] += 1
            # Avoid decoding video payloads just to obtain a header timestamp.
            if name in {"/camera/color/image_raw", "/camera/color/camera_info", "/utlidar/cloud", "/simulation/ground_truth", "/odom"}:
                msg = store.deserialize_cdr(raw, typ)
                stamp = int(msg.header.stamp.sec) * 10**9 + int(msg.header.stamp.nanosec)
                timestamps.setdefault(name, []).append(stamp)
                receipt_delays.setdefault(name, []).append(receipt - stamp)
            elif name == "/simulation/epoch":
                epochs.add(int(store.deserialize_cdr(raw, typ).data))
    for name, stamps in timestamps.items():
        gaps = [b-a for a, b in zip(stamps, stamps[1:])]
        report[name].update(first_capture_ns=stamps[0], last_capture_ns=stamps[-1],
                            non_increasing_headers=sum(g <= 0 for g in gaps),
                            max_capture_gap_ns=max(gaps, default=None),
                            min_receipt_minus_capture_ns=min(receipt_delays[name]),
                            max_receipt_minus_capture_ns=max(receipt_delays[name]))
    truth = sorted(timestamps.get("/simulation/ground_truth", []))
    for name in ("/utlidar/cloud", "/camera/color/image_raw"):
        errors = []
        for stamp in timestamps.get(name, []):
            i = bisect.bisect_left(truth, stamp)
            candidates = truth[max(0, i-1):i+1]
            if candidates:
                errors.append(min(abs(stamp-t) for t in candidates))
        if name in report:
            report[name]["nearest_ground_truth_max_delta_ns"] = max(errors, default=None)
    images = timestamps.get("/camera/color/image_raw", [])
    info = timestamps.get("/camera/color/camera_info", [])
    return {"topics": report, "simulation_epochs": sorted(epochs),
            "camera_info_headers_match_images": bool(images) and images == info,
            "clock": "ROS header acquisition time; bag receipt time reported separately",
            "drop_accounting": "unknown; header gaps do not prove transport loss"}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bag", type=Path)
    args = parser.parse_args()
    print(json.dumps(inspect(args.bag), indent=2))
