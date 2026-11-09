#!/usr/bin/env python3
"""Operator-only future model-file import through Wendy's authenticated host shell."""
import argparse
import json
from pathlib import Path
import subprocess
import sys

from serve import PINS, ROOT

DESTINATION = "/var/lib/wendy/volumes/inference-models/" + PINS["model"]["file"]


def receipt(output):
    rows = []
    for line in output.splitlines():
        try:
            row = json.loads(line)
        except ValueError:
            continue
        if isinstance(row, dict) and row.get("status") == "imported_or_verified":
            rows.append(row)
    if len(rows) != 1 or rows[0] != {"status": "imported_or_verified", "path": DESTINATION,
                                  "sha256": PINS["model"]["sha256"], "bytes": PINS["model"]["bytes"]}:
        raise ValueError("Missing or mismatched importer success receipt; CLI exit zero alone is insufficient")
    return rows[0]


def payload(reference):
    bundle = {name: (ROOT / name).read_text() for name in ["serve.py", "import_model.py", "pins.json"]}
    # Structured argv, not shell interpolation. HostShell's command runs as root;
    # only these three small source files are staged in a temporary directory.
    return ("import json,pathlib,runpy,sys,tempfile\n"
            f"bundle=json.loads({json.dumps(bundle)!r})\n"
            "with tempfile.TemporaryDirectory(prefix='inference-import-') as directory:\n"
            " for name,body in bundle.items(): pathlib.Path(directory,name).write_text(body)\n"
            " sys.path.insert(0,directory)\n"
            f" sys.argv=['import_model.py','--live-import','--clearance-reference',{reference!r}]\n"
            " runpy.run_path(str(pathlib.Path(directory,'import_model.py')),run_name='__main__')\n")


def store_output(directory, stdout, stderr):
    for name, value in [("stdout", stdout), ("stderr", stderr)]:
        data = value.encode("utf-8") if isinstance(value, str) else value or b""
        (directory / f"host-shell.{name}.txt").write_bytes(data)


def failed(directory, error, *, remote_outcome="unknown"):
    result = {"status": "failed", "error": error, "remote_outcome": remote_outcome}
    (directory / "result.json").write_text(json.dumps(result, indent=2))
    print(error, file=sys.stderr)
    return 1


def main(argv=None, *, timeout=900):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--live-import", action="store_true")
    parser.add_argument("--clearance-reference", required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args(argv)
    if not args.live_import:
        parser.error("No Thor access without --live-import after renewed clearance and explicit deployment go")
    args.output.mkdir(parents=True, exist_ok=False)
    command = ["wendy", "--json", "--device", PINS["device"]["selector"], "device", "shell", "--",
               "python3", "-c", payload(args.clearance_reference)]
    try:
        result = subprocess.run(command, stdin=subprocess.DEVNULL, capture_output=True, timeout=timeout)
    except subprocess.TimeoutExpired as error:
        store_output(args.output, error.stdout, error.stderr)
        return failed(args.output, f"Host import timed out after {timeout}s; remote outcome is unknown. Inspect retained output and destination before retrying")
    except OSError as error:
        store_output(args.output, None, None)
        return failed(args.output, f"Unable to start host import: {type(error).__name__}: {error}", remote_outcome="not_started")
    store_output(args.output, result.stdout, result.stderr)
    try:
        if result.returncode != 0:
            raise ValueError(f"Host import failed with CLI exit {result.returncode}; inspect retained output")
        verified = receipt(result.stdout)
    except ValueError as error:
        return failed(args.output, str(error))
    (args.output / "receipt.json").write_text(json.dumps(verified, indent=2))
    (args.output / "result.json").write_text(json.dumps({"status": "verified", "receipt": verified}, indent=2))
    print(json.dumps(verified))
    return 0


if __name__ == "__main__":
    sys.exit(main())
