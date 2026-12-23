"""Operator-side Wendy Data snapshots and a persistent plain-language request."""

from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import socket
import struct
import subprocess
import tempfile
import time
from urllib.parse import quote

from .contracts import MAX_DOCUMENT, digest, parse_json
from .network import Client
from .recording import MAX_EXPORT_RECORD


def stop(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


@contextmanager
def connection(url=None, device=None, token=None, cli="wendy"):
    if url:
        yield Client(url, token, timeout=60.)
        return
    if not device:
        raise ValueError("provide --device for Wendy Net forwarding or an explicit --url")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    with tempfile.TemporaryFile() as logs:
        process = subprocess.Popen([cli, "net", "forward", f"{port}:18099", "--device", device],
                                   stdout=logs, stderr=logs, stdin=subprocess.DEVNULL)
        try:
            client = Client(f"http://127.0.0.1:{port}", token, timeout=2.)
            deadline = time.monotonic() + 15
            while time.monotonic() < deadline and process.poll() is None:
                try:
                    client.request("/healthz")
                    client.timeout = 60.
                    break
                except (OSError, ValueError):
                    time.sleep(.2)
            else:
                logs.seek(0)
                raise RuntimeError("Wendy Net forward did not become ready: " + logs.read(2048).decode(errors="replace"))
            yield client
        finally:
            stop(process)


class Watcher:
    def __init__(self, client, device, *, source_device=None, app="dev.wendy.perception", streams=None, cli="wendy"):
        self.client, self.device, self.cli = client, device, cli
        self.source_device, self.app = source_device or device, app
        # Media must arrive before observations; feature records before labels.
        self.streams = streams or (["lifecycle", "media", "inputs", "labels"] if app == "dev.wendy.learning"
                                   else ["frames", "audio", "observations"])
        self.fingerprints = {}

    def export(self, stream, path):
        with tempfile.TemporaryFile() as logs:
            process = subprocess.Popen([self.cli, "--json", "data", "export-stream", self.app, stream,
                                        "--device", self.device, "-o", str(path)],
                                       stdout=logs, stderr=logs, stdin=subprocess.DEVNULL)
            try:
                deadline = time.monotonic() + 30
                while process.poll() is None:
                    if time.monotonic() > deadline or path.exists() and path.stat().st_size > MAX_DOCUMENT:
                        raise RuntimeError("export exceeded its 30-second/64-MiB snapshot budget")
                    time.sleep(.05)
                if process.returncode:
                    logs.seek(0)
                    raise RuntimeError(logs.read(1024).decode(errors="replace"))
            finally:
                stop(process)

    def import_file(self, stream, path):
        if path.stat().st_size > MAX_DOCUMENT:
            raise ValueError("export exceeds byte budget")
        raw = path.read_bytes()
        if len(raw) > MAX_DOCUMENT:
            raise ValueError("export exceeds byte budget")
        sha = hashlib.sha256(raw).hexdigest()
        if self.fingerprints.get(stream) == sha:
            return 0
        count, offset, batch = 0, 0, bytearray()
        while offset < len(raw):
            if len(raw) - offset < 8:
                raise ValueError("truncated export header")
            length, _ = struct.unpack_from("!II", raw, offset)
            end = offset + 8 + length
            if not 0 < length <= MAX_EXPORT_RECORD or end > len(raw):
                raise ValueError("invalid export framing")
            batch.extend(raw[offset:end])
            offset = end
            if len(batch) >= 1024 * 1024 or offset == len(raw):
                result = self.client.request("/v1/records/import", raw=bytes(batch),
                                             headers={"X-Wendy-Source-Device": self.source_device})
                count += result["imported"]
                batch.clear()
        self.fingerprints[stream] = sha
        return count

    def once(self):
        result = {"streams": {}, "errors": {}}
        with tempfile.TemporaryDirectory(prefix="wendy-learning-export-") as directory:
            for index, stream in enumerate(self.streams):
                try:
                    path = Path(directory) / f"{index}.wdr"
                    self.export(stream, path)
                    result["streams"][stream] = self.import_file(stream, path)
                except (OSError, ValueError, RuntimeError) as error:
                    result["errors"][stream] = str(error)[:512]
        return result


def add_commands(sub):
    learn = sub.add_parser("learn", help="Follow local Wendy Data and keep a custom model running")
    learn.add_argument("intent")
    learn.add_argument("--id")
    learn.add_argument("--source")
    learn.add_argument("--family")
    learn.add_argument("--domain", choices=("physical", "simulation"), default="physical")
    learn.add_argument("--max-fits", type=int, default=3)
    learn.add_argument("--app", default="dev.wendy.perception")
    learn.add_argument("--stream", action="append")
    learn.add_argument("--source-device", help="Identity recorded in existing input/label references")
    learn.add_argument("--interval", type=float, default=10.)
    learn.add_argument("--once", action="store_true", help="Import once and leave the persistent request running")
    learn.add_argument("--no-import", action="store_true", help="Use records already arriving at the service")
    label = sub.add_parser("label", help="Give a retained input a verified operator label")
    label.add_argument("id")
    label.add_argument("--input-file", type=Path, required=True)
    label.add_argument("--target", required=True, help="Class name or JSON regression/localization target")
    for parser in (learn, label):
        parser.add_argument("--url")
        parser.add_argument("--device")
        parser.add_argument("--cli", default="wendy")


def run(args):
    if args.command == "learn" and not 1 <= args.interval <= 300:
        raise ValueError("polling interval must be 1..300 seconds")
    with connection(args.url, args.device, os.environ.get("LEARNING_TOKEN"), args.cli) as client:
        if args.command == "label":
            try:
                target = json.loads(args.target)
            except json.JSONDecodeError:
                target = args.target
            print(json.dumps(client.request("/v1/learn/" + quote(args.id, safe="") + "/label",
                                           {"input": parse_json(args.input_file.read_bytes()), "target": target})))
            return
        request = {"id": args.id or "request-" + digest([args.intent, args.source, args.family, args.domain])[:16],
                   "intent": args.intent, "domain": args.domain, "max_fits": args.max_fits}
        for field in ("source", "family"):
            if getattr(args, field):
                request[field] = getattr(args, field)
        client.request("/v1/learn", request)
        watcher = Watcher(client, args.device, source_device=args.source_device, app=args.app,
                          streams=args.stream, cli=args.cli) if args.device and not args.no_import else None
        previous = None
        try:
            while True:
                imported = watcher.once() if watcher else None
                state = client.request("/v1/learn/" + quote(request["id"], safe=""))
                view = {key: state.get(key) for key in ("id", "status", "source", "examples", "labels", "fits", "predictions", "inference_mode", "needs", "error")}
                if state.get("latest"):
                    view["latest"] = state["latest"]
                if state.get("unlabeled"):
                    view["next_input_to_label"] = state["unlabeled"][0]
                if imported and imported["errors"]:
                    view["import_errors"] = imported["errors"]
                rendered = json.dumps(view, sort_keys=True)
                if rendered != previous:
                    print(rendered, flush=True)
                    previous = rendered
                if args.once:
                    break
                time.sleep(args.interval)
        except KeyboardInterrupt:
            print("Watcher stopped; the learning request remains on the service.", flush=True)
