"""Run the normal publisher unchanged and observe only its TCP byte counters.

macOS nettop observes the owned CLI PID. It neither intercepts plaintext nor
alters authentication, transport, speed or command exit. A missing observation
is a real fixture failure in the Swift spec, never a successful regression.
"""
import argparse
import csv
import datetime
import json
import hashlib
from pathlib import Path
import subprocess
import threading
import time


def measure_transfers(rows):
    # nettop's CSV header determines the byte column; do not infer a
    # successful observation from a command's wall time or terminal text.
    column = None
    connections = {}
    clock_origin = None
    previous_clock = None
    day_offset = 0
    for sample in rows:
        fields = sample["fields"]
        if "bytes_out" in fields:
            column = fields.index("bytes_out")
            continue
        if column is None or len(fields) <= column:
            continue
        label = next((f.strip() for f in fields if f.strip().startswith(("tcp4 ", "tcp6 "))), None)
        if label is None or not fields[column].strip().isdigit():
            continue
        # nettop block-buffers stdout when piped. Use its own per-row
        # observation clock, never Python's eventual line-arrival time.
        try:
            observed = datetime.datetime.strptime(fields[0], "%H:%M:%S.%f")
        except ValueError:
            continue
        seconds = (observed.hour * 3600 + observed.minute * 60
                   + observed.second + observed.microsecond / 1_000_000)
        if previous_clock is not None and seconds + day_offset < previous_clock - 43200:
            day_offset += 86400
        seconds += day_offset
        previous_clock = seconds
        if clock_origin is None:
            clock_origin = seconds
        connections.setdefault(label, []).append((seconds - clock_origin, int(fields[column])))
    transfers = []
    for label, samples in connections.items():
        previous = 0
        bulk = []
        for seconds, count in samples:
            delta = count - previous
            previous = count
            # Ignore handshakes and small status/wrap RPCs after upload.
            if delta >= 256 * 1024:
                bulk.append((seconds, delta))
        if len(bulk) >= 2:
            transfers.append({"connection": label,
                              "activeSeconds": bulk[-1][0] - bulk[0][0],
                              "bulkBytes": sum(delta for _, delta in bulk),
                              "bulkSamples": len(bulk)})
    return transfers


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--timeline", type=Path, required=True)
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    command = args.command
    if command[:1] == ["--"]:
        command = command[1:]
    if command[:3] != ["wendy", "app", "publish"]:
        parser.error("only the normal wendy app publish command is supported")
    source_sha = hashlib.sha256(Path(__file__).read_bytes()).hexdigest()
    started = time.monotonic()
    cli = subprocess.Popen(command)
    observer = None
    rows = []
    errors = []
    status = 1
    try:
        observer = subprocess.Popen(
            ["/usr/bin/nettop", "-m", "tcp", "-n", "-x", "-J", "bytes_out",
             "-p", str(cli.pid), "-L", "0", "-s", "1"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, bufsize=1)

        def read():
            for line in observer.stdout:
                rows.append({"seconds": time.monotonic() - started,
                             "fields": next(csv.reader([line]))})

        reader = threading.Thread(target=read, daemon=True)
        reader.start()
        status = cli.wait()
    finally:
        if observer is not None:
            observer.terminate()
            observer.wait(timeout=5)
            reader.join(timeout=5)
            errors = observer.stderr.read().splitlines()
        if cli.poll() is None:
            cli.terminate()
            cli.wait(timeout=5)
        transfers = measure_transfers(rows)
        args.timeline.write_text(json.dumps({
            "cliPID": cli.pid, "cliExit": status, "observerSourceSHA256": source_sha,
            "seconds": time.monotonic() - started,
            "utc": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            "observerErrors": errors, "samples": rows, "transfers": transfers,
            "scope": "owned CLI TCP counters; TLS payload is not inspected"
        }, indent=2) + "\n")
    raise SystemExit(status if status >= 0 else 128 - status)


if __name__ == "__main__":
    main()
