"""Bounded, resumable reliability run in an isolated Wendy test app.

No live inputs or Cloud recipients. Fixtures stay outside the repository.
Run as the test container's entrypoint; it supervises only its own children.
"""

import argparse
from collections import Counter
from datetime import datetime, timezone
import json
import hashlib
import logging
import os
from pathlib import Path
import signal
import subprocess
import sys
import threading
import time
import urllib.request
import urllib.error
import uuid


def stamp(seconds=None):
    return datetime.fromtimestamp(seconds or time.time(), timezone.utc).isoformat()


def save(path, value):
    temporary = path.with_suffix(".tmp")
    with temporary.open("w") as stream:
        json.dump(value, stream, allow_nan=False)
        stream.flush()
        os.fsync(stream.fileno())
    temporary.replace(path)


def fixtures(root, original):
    import av
    import cv2
    import numpy as np
    import wave
    from media.core import wav_bytes

    image = cv2.imread(str(original / "cats.jpg"))
    if image is None:
        raise ValueError("cats.jpg fixture missing")
    image = cv2.resize(image, (640, 480))
    with av.open(str(root / "changing.mp4"), "w") as output:
        stream = output.add_stream("libx264", rate=2)
        stream.width, stream.height, stream.pix_fmt = 640, 480, "yuv420p"
        stream.options = {"preset": "ultrafast", "crf": "18", "threads": "1"}
        for index in range(240):
            frame = image.copy() if index // 40 % 2 == 0 else np.zeros_like(image)
            if 80 <= index < 120:
                left = (index - 80) * 10
                cv2.rectangle(frame, (left, 420), (left + 30, 460), (240, 240, 240), -1)
            for packet in stream.encode(av.VideoFrame.from_ndarray(frame, format="bgr24")):
                output.mux(packet)
        for packet in stream.encode():
            output.mux(packet)
    with wave.open(str(original / "jfk.wav"), "rb") as reader:
        if (reader.getframerate(), reader.getnchannels(), reader.getsampwidth()) != (16000, 1, 2):
            raise ValueError("expected 16 kHz PCM16 mono speech fixture")
        pcm = np.frombuffer(reader.readframes(reader.getnframes()), "<i2").astype(np.float32) / 32768
    phrase = np.concatenate([pcm, np.zeros(48000, np.float32)])
    sound = np.tile(phrase, 1 + 120 * 16000 // len(phrase))[:120 * 16000]
    # The second minute contains two time-offset utterances. No diarization or
    # word-error accuracy is inferred from successfully transcribing this mix.
    sound[60 * 16000:] = .6 * sound[60 * 16000:] + .35 * np.roll(sound[60 * 16000:], 6400)
    (root / "overlapping.wav").write_bytes(wav_bytes(sound))


def media_worker(args):
    from media import capture
    from media.runtime import Client, Runtime

    root = Path(args.directory)
    metrics = Counter()
    lock = threading.Lock()

    class CheckedClient(Client):
        def emit(self, sample, prop, value, *rest, **kwargs):
            record = super().emit(sample, prop, value, *rest, **kwargs)
            with lock:
                if prop == "object_counts" and sample.media_time_ms is not None:
                    offset = sample.media_time_ms / 1000
                    if 3 < offset % 20 < 17:
                        expected = int(offset // 20) % 2 == 0
                        found = json.loads(value).get("cat", 0) > 0
                        metrics["cat_true_positive" if expected and found else
                                "cat_miss" if expected else
                                "cat_false_positive" if found else "cat_true_negative"] += 1
                if prop == "transcript":
                    metrics["transcript_windows"] += 1
                    if sample.media_time_ms is not None and sample.media_time_ms >= 60000:
                        metrics["overlapping_transcript_windows"] += 1
            return record

    def repeated(reader, gap):
        def read(source, queue, stop, status):
            while not stop.is_set():
                reader(source, queue, stop, status)
                # EOF is reported unavailable by the real adapter. New replay
                # sessions get new epochs, preserving the coverage gap.
                if stop.wait(gap if source["id"].endswith("0") else 2):
                    return
        return read

    capture.video = repeated(capture.video, 20)
    capture.audio = repeated(capture.audio, 10)
    config = {"version": 1, "accelerator": "tensorrt", "describe_every_seconds": 60,
              "video": [{"id": f"soak-video-{i}", "entity": "soak-room", "kind": "replay",
                         "path": str(root / "changing.mp4"), "fps": 2} for i in range(4)],
              "audio": [{"id": f"soak-audio-{i}", "entity": "soak-room", "kind": "replay",
                         "path": str(root / "overlapping.wav"), "fps": 2} for i in range(2)]}
    runtime = Runtime(config, CheckedClient(args.api))
    signal.signal(signal.SIGTERM, lambda *_: runtime.stop.set())

    def report():
        while True:
            with runtime.lock:
                statistics = dict(runtime.stats)
            with lock:
                truth = dict(metrics)
            queues = {}
            for name in ("video", "audio", "transcribe", "describe"):
                queue = getattr(runtime, name)
                with queue.condition:
                    queues[name] = {"dropped": queue.dropped, "pending": len(queue.items)}
            save(root / "worker.json", {"epoch": runtime.epoch, "at": time.time(),
                                      "phase": runtime.phase, "statistics": statistics,
                                      "ground_truth": truth, "queues": queues})
            if runtime.stop.wait(5):
                return

    reporter = threading.Thread(target=report, daemon=True)
    reporter.start()
    return runtime.run()


def supervisor(args):
    root = Path(args.directory)
    root.mkdir(parents=True, exist_ok=True)
    # Optional shared model cache is separate from all test state and journals.
    for name in ("models", "engines"):
        target = Path("/cache") / name
        link = Path("/data") / name
        if target.is_dir() and not link.exists():
            link.symlink_to(target, target_is_directory=True)
    if not (root / "changing.mp4").exists():
        fixtures(root, Path(args.fixtures))
    report_path = root / "report.json"
    stopping = threading.Event()
    signal.signal(signal.SIGTERM, lambda *_: stopping.set())
    def digest(path):
        with Path(path).open("rb") as stream:
            return hashlib.file_digest(stream, "sha256").hexdigest()
    version = {"binary_sha256": digest("/usr/local/bin/wendy-perception"),
               "configuration_sha256": digest("/etc/wendy-perception/perception.json"),
               "test_sha256": digest(__file__)}
    report = json.loads(report_path.read_text()) if report_path.exists() else {
        "run_id": uuid.uuid4().hex, "started_at": stamp(), "started_unix": time.time(),
        "requested_seconds": args.seconds, "status": "running", "origin": "replayed/simulated",
        "expected_real_home_inputs": False, "cloud_notifications_sent": False,
        "service_starts": 0, "planned_restarts": 0, "unexpected_exits": 0,
        "completed_cycles": 0, "missed_alerts": 0, "unexpected_alerts": 0,
        "query_failures": 0, "observation_failures": 0, "recording_errors": 0,
        "timeline_verified": 0, "evidence_verified": 0, "media_runs": {},
        "seen_notifications": [], "resource_samples": 0, "max_memory_bytes": 0,
        "max_database_bytes": 0, "minimum_free_bytes": None,
        "active_service_seconds": 0, "resume_count": 0, **version}
    if any(report.get(key) != value for key,value in version.items()):
        report.update(status="failed", fatal_error="Test inputs or binary changed; start a new run directory")
        save(report_path,report)
    if report["status"] != "running":
        print(json.dumps(report), flush=True)
        while not stopping.wait(60):
            pass
        return 0 if report["status"] == "passed" else 1
    report["resume_count"] += 1
    duration = report["requested_seconds"]
    deadline = report["started_unix"] + duration
    seen = set(report["seen_notifications"])
    service = worker = None
    log = (root / "current.log").open("a", buffering=1)
    sequence = 0
    epoch = uuid.uuid4().hex
    cycle_started = time.monotonic()
    cycle_events = Counter()
    cycle_valid = True
    last_sample = time.monotonic()
    last_check = 0
    next_restart = time.monotonic() + args.restart_seconds

    def request(path, body=None):
        data = None if body is None else json.dumps(body).encode()
        req = urllib.request.Request(args.api + path, data=data, headers={"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=5) as response:
            return json.loads(response.read(1 << 20))

    def stop_child(child, during_wait=None):
        if child is None or child.poll() is not None:
            return
        os.killpg(child.pid, signal.SIGTERM)
        deadline = time.monotonic() + 15
        while child.poll() is None:
            if during_wait is not None:
                during_wait()
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                os.killpg(child.pid, signal.SIGKILL)
                child.wait(timeout=5)
                return
            try:
                child.wait(timeout=min(1, remaining))
            except subprocess.TimeoutExpired:
                pass

    def collect_worker():
        try:
            value = json.loads((root / "worker.json").read_text())
            report["media_runs"][value["epoch"]] = value
        except (OSError, ValueError):
            pass

    def start_children():
        nonlocal service, worker, cycle_started, cycle_valid, cycle_events, epoch, log
        # Rotate only this run's log, bounded to two files.
        log.close()
        current = root / "current.log"
        if current.exists():
            current.replace(root / "previous.log")
        log = current.open("w", buffering=1)
        service = subprocess.Popen(["/usr/local/bin/wendy-perception", "--listen", args.api.removeprefix("http://"),
                                    "--data-dir", str(root),
                                    "--config", "/etc/wendy-perception/perception.json",
                                    "--media-config", "/etc/wendy-perception/media.json"],
                                   stdout=log, stderr=log, start_new_session=True)
        report["service_starts"] += 1
        ready = False
        for _ in range(50):
            try:
                request("/healthz")
                ready = True
                break
            except Exception:
                if service.poll() is not None:
                    break
                stopping.wait(.2)
        if not ready:
            raise RuntimeError("isolated perception service did not start")
        worker = subprocess.Popen([sys.executable, __file__, "--worker", "--api", args.api,
                                   "--directory", str(root)], stdout=log, stderr=log, start_new_session=True)
        cycle_started = time.monotonic()
        epoch = uuid.uuid4().hex
        cycle_events = Counter()
        cycle_valid = True

    def observe(source, prop, value, unit=""):
        nonlocal sequence
        sequence += 1
        return request("/v1/observations", {"version": 1, "id": epoch + "-" + str(sequence),
                       "source": source, "entity": "soak-equipment", "property": prop, "origin": "simulated",
                       "at": stamp(), "epoch": epoch, "sequence": sequence, "value": value, "unit": unit,
                       "clock_domain": "UTC/test-presentation", "clock_error_ms": 0, "valid_for_ms": 3000,
                       "quality": "good"})

    def keep_equipment_reporting():
        nonlocal last_sample
        # Equipment is an independent producer. A slow media shutdown must not
        # silently add another source outage to the next equipment cycle.
        observe("soak-cooling", "running", {"bool": False})
        observe("soak-temperature", "temperature", {"number": 20}, "Cel")
        now = time.monotonic()
        report["active_service_seconds"] += min(now - last_sample, 2)
        last_sample = now

    def retained_query(query):
        try:
            return request("/v1/query", query)["data"]
        except urllib.error.HTTPError as exc:
            detail = exc.read(4096).decode("utf-8", errors="replace")
            if exc.code == 400 and any(message in detail for message in
                ("media expired, evicted or was never archived", "timeline entry expired or does not exist")):
                report["retention_races_disclosed"] = report.get("retention_races_disclosed", 0) + 1
                return None
            raise

    def check():
        nonlocal cycle_valid
        health = request("/healthz")
        report["current_health"] = health
        report["recording_errors"] = max(report["recording_errors"], health["recording_errors"])
        report["memory"] = request("/v1/memory")
        alerts = request("/v1/query", {"mode": "alerts", "origin": "simulated", "limit": 20})["data"]
        for notification in alerts["notifications"]:
            if notification["id"] not in seen:
                seen.add(notification["id"])
                cycle_events[notification["rule_id"] + "/" + notification["kind"]] += 1
                if notification["delivery"] != "local":
                    report["unexpected_alerts"] += 1
        report["last_alerts"] = alerts
        timeline = request("/v1/query", {"mode": "timeline", "origin": "replayed", "entity": "soak-room", "limit": 4})["data"]
        report["timeline_evicted"] = timeline["evicted_entries"]
        if timeline["entries"]:
            entry = timeline["entries"][-1]
            detail = retained_query({"mode": "episode", "origin": "replayed", "id": entry["id"]})
            if detail is not None:
                if detail["entry"]["first"]["origin"] != "replayed":
                    raise AssertionError("replay origin changed")
                report["timeline_verified"] += 1
            for reference in detail["evidence"] if detail is not None else []:
                if reference["available"]:
                    evidence = retained_query({"mode": "evidence", "origin": "replayed", "id": entry["id"],
                                       "media_kind": reference["kind"], "sha256": reference["sha256"]})
                    if evidence is None:
                        continue
                    import base64
                    import hashlib
                    if hashlib.sha256(base64.b64decode(evidence["data"], validate=True)).hexdigest() != reference["sha256"]:
                        raise AssertionError("evidence integrity failed")
                    report["evidence_verified"] += 1
                    break
        physical = request("/v1/query", {"mode": "state"})["data"]
        if physical["states"]:
            raise AssertionError("test inputs leaked into physical state")
        report["resource_samples"] += 1
        try:
            memory = int(Path("/sys/fs/cgroup/memory.current").read_text())
            report["max_memory_bytes"] = max(memory, report["max_memory_bytes"])
            report["last_memory_bytes"] = memory
            report["cpu_stat"] = Path("/sys/fs/cgroup/cpu.stat").read_text()
        except OSError:
            # Some Wendy runtimes do not mount cgroup counters in the app.
            # PSS sums proportional resident memory across this PID namespace.
            memory = 0
            cpu_seconds = 0
            processes = 0
            for path in Path("/proc").glob("[0-9]*"):
                try:
                    lines = (path / "smaps_rollup").read_text().splitlines()
                    memory += next(int(line.split()[1]) * 1024 for line in lines if line.startswith("Pss:"))
                    fields = (path / "stat").read_text().rsplit(")", 1)[1].split()
                    cpu_seconds += (int(fields[11]) + int(fields[12])) / os.sysconf("SC_CLK_TCK")
                    processes += 1
                except (OSError, ValueError, StopIteration):
                    continue
            report["memory_measurement"] = "sum of process PSS in the test container; GPU allocations may not all appear"
            report["resource_measurement_unavailable"] = processes == 0
            report["max_memory_bytes"] = max(memory, report["max_memory_bytes"])
            report["last_memory_bytes"] = memory
            report["active_process_cpu_seconds"] = cpu_seconds
        report["max_database_bytes"] = max(report["max_database_bytes"], (root / "perception.db").stat().st_size)
        disk = os.statvfs("/data")
        free = disk.f_bfree * disk.f_frsize
        report["minimum_free_bytes"] = min(free, report["minimum_free_bytes"] or free)
        if free < 1 << 30:
            raise RuntimeError("stopping isolated test before exhausting shared device storage")

    try:
        start_children()
        while time.time() < deadline and not stopping.is_set():
            now = time.monotonic()
            if service.poll() is not None or worker.poll() is not None:
                report["unexpected_exits"] += 1
                collect_worker()
                stop_child(worker)
                stop_child(service)
                start_children()
            phase = now - cycle_started
            if phase >= 120:
                try:
                    check()
                except Exception as exc:
                    report["query_failures"] += 1
                    report["last_error"] = type(exc).__name__
                    cycle_valid = False
                if cycle_valid:
                    for rule in ("heat", "missing-source", "cooling-response"):
                        for kind in ("opened", "recovered"):
                            count = cycle_events[rule + "/" + kind]
                            report["missed_alerts"] += max(0, 1 - count)
                            report["unexpected_alerts"] += max(0, count - 1)
                    report["completed_cycles"] += 1
                else:
                    report["incomplete_cycles"] = report.get("incomplete_cycles", 0) + 1
                cycle_started = now
                cycle_events = Counter()
                cycle_valid = True
                phase = 0
                if now >= next_restart:
                    collect_worker()
                    stop_child(worker, keep_equipment_reporting)
                    stop_child(service)
                    report["planned_restarts"] += 1
                    start_children()
                    next_restart = time.monotonic() + args.restart_seconds
                    now = time.monotonic()
            try:
                observe("soak-cooling", "running", {"bool": 40 <= phase < 70})
                if not 100 <= phase < 112:
                    observe("soak-temperature", "temperature", {"number": 30 if 20 <= phase < 23 or 40 <= phase < 70 else 20}, "Cel")
                report["active_service_seconds"] += min(now - last_sample, 2)
            except Exception as exc:
                report["observation_failures"] += 1
                report["last_error"] = type(exc).__name__
                cycle_valid = False
            last_sample = now
            if now - last_check >= 5:
                collect_worker()
                try:
                    check()
                except Exception as exc:
                    report["query_failures"] += 1
                    report["last_error"] = type(exc).__name__
                report["updated_at"] = stamp()
                report["elapsed_seconds"] = time.time() - report["started_unix"]
                report["seen_notifications"] = sorted(seen)[-10000:]
                save(report_path, report)
                last_check = now
            stopping.wait(max(0, 1 - (time.monotonic() - now)))
    except Exception as exc:
        report["status"] = "failed"
        report["fatal_error"] = str(exc)
    finally:
        collect_worker()
        stop_child(worker)
        stop_child(service)
        log.close()
        report["updated_at"] = stamp()
        report["elapsed_seconds"] = time.time() - report["started_unix"]
        report["seen_notifications"] = sorted(seen)[-10000:]
        if report["status"] == "running" and time.time() >= deadline:
            totals = Counter()
            truth = Counter()
            for run in report["media_runs"].values():
                totals.update(run["statistics"])
                truth.update(run["ground_truth"])
            problems = []
            for name in ("unexpected_exits", "missed_alerts", "unexpected_alerts", "query_failures", "observation_failures", "recording_errors"):
                if report[name]:
                    problems.append(name)
            if report["completed_cycles"] < max(1, int(duration // 120) - report["planned_restarts"] - 3):
                problems.append("insufficient completed equipment cycles")
            if totals["video_tensorrt_samples"] < duration * 4 or totals["audio_samples"] < duration * .5:
                problems.append("insufficient concurrent inference throughput")
            if any(value for name, value in totals.items() if name.endswith("_errors") or name == "worker_failures"):
                problems.append("media processing errors")
            if not truth["overlapping_transcript_windows"] or not truth["cat_true_positive"] or not truth["cat_true_negative"]:
                problems.append("ground truth cases not exercised")
            # Report detector errors separately; the fixed fixture is a test of
            # continuity and plumbing, not an estimate of home detection accuracy.
            for name in ("timeline_verified", "evidence_verified"):
                if not report.get(name):
                    problems.append(name + " not exercised")
            if duration >= 600 and not report.get("timeline_evicted"):
                problems.append("timeline quota not exercised")
            if duration >= 86400 and not report["planned_restarts"]:
                problems.append("restart recovery not exercised")
            report.update(status="failed" if problems else "passed", problems=problems,
                          statistics=dict(totals), ground_truth=dict(truth),
                          completed_24_hours=duration >= 86400 and report["elapsed_seconds"] >= 86400)
        save(report_path, report)
        print(json.dumps({key: value for key, value in report.items() if key not in ("seen_notifications", "media_runs", "last_alerts")}), flush=True)
    if report["status"] != "running":
        # Keep the finished report inspectable through container_exec without
        # restarting the test under an unless-stopped container policy.
        while not stopping.wait(60):
            pass
    return 0 if report["status"] in ("running", "passed") else 1


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--worker", action="store_true")
    parser.add_argument("--seconds", type=int, default=86400)
    parser.add_argument("--restart-seconds", type=int, default=1800)
    parser.add_argument("--api", default="http://127.0.0.1:8099")
    parser.add_argument("--directory", default="/data/soak")
    parser.add_argument("--fixtures", default="/opt/wendy/fixtures")
    args = parser.parse_args()
    if not 180 <= args.seconds <= 172800 or args.restart_seconds < 120:
        parser.error("seconds must be 180..172800 and restart-seconds at least 120")
    if args.api != "http://127.0.0.1:8099":
        parser.error("isolated test uses only loopback port 8099")
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(name)s %(message)s")
    return media_worker(args) if args.worker else supervisor(args)


if __name__ == "__main__":
    raise SystemExit(main())
