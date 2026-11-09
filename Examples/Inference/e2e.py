#!/usr/bin/env python3
"""One Thor/model/Pi acceptance entry point. Currently fails closed before network IO."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import urllib.error
import urllib.parse

from openwebui.preflight import readiness_failures
from validate import Client, MODEL, PINS, api, events, pi, require


def device_snapshot(directory, label, operator_config):
    env = {key: value for key, value in os.environ.items() if key in {"PATH", "TMPDIR", "LANG"}}
    env["WENDY_CONFIG_DIR"] = str(operator_config)
    command = ["wendy", "--device", PINS["device"]["selector"], "--json", "device", "top", "--read-only"]
    result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=20)
    (directory / (label + ".stdout.json")).write_text(result.stdout)
    (directory / (label + ".stderr.txt")).write_text(result.stderr)
    require(result.returncode == 0, f"Device observation failed: {result.stderr}")
    json.loads(result.stdout)  # Keep literal metrics; manual peak/headroom review is still required.


def reclaim(client, directory, operator_config):
    # Only reached after real connector/identity gates are implemented and reviewed,
    # and only when the operator explicitly supplied --live-reclaim.
    stream = client.long_request()
    try:
        env = {key: value for key, value in os.environ.items() if key in {"PATH", "TMPDIR", "LANG"}}
        env["WENDY_CONFIG_DIR"] = str(operator_config)
        command = ["wendy", "--device", PINS["device"]["selector"], "--json",
                   "device", "apps", "stop", PINS["app_id"]]
        result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=30)
        (directory / "stop.stdout.json").write_text(result.stdout)
        (directory / "stop.stderr.txt").write_text(result.stderr)
        require(result.returncode == 0, f"Stopping only the inference app failed: {result.stderr}")
        require(json.loads(result.stdout).get("status") == "stopped", "Missing stopped-app evidence")
        try:
            list(events(stream))
        except (ValueError, AssertionError, ConnectionError) as error:
            (directory / "interrupted-client.json").write_text(json.dumps({"interrupted": True, "cause": str(error)}))
        else:
            raise AssertionError("In-flight request ended cleanly; stop-during-generation cancellation is unproven")
        # A healthy connector may retain its TCP listener after upstream stop.
        # Require the model service to be unavailable; HTTP 401 is not reclaim proof.
        try:
            with client.open("/health", timeout=5):
                raise AssertionError("Stopped inference app still reports healthy")
        except urllib.error.HTTPError as error:
            with error:
                require(error.code in {502, 503}, f"Unexpected stopped upstream HTTP status {error.code}")
        except urllib.error.URLError as error:
            require(isinstance(error.reason, ConnectionRefusedError), f"Unproven stop: {error}")
    finally:
        stream.close()
    device_snapshot(directory, "after-stop", operator_config)


def checks(args):
    # This code becomes reachable only after the missing real integrations replace
    # readiness_failures(), and session logs/effective wiring have been inspected. A supplied URL,
    # boolean or JSON declaring 'cloud' is never route evidence.
    require(urllib.parse.urlsplit(args.openwebui_url).scheme == "https", "OpenWebUI requires HTTPS")
    model_key = os.environ["INFERENCE_API_KEY"]
    webui_key = os.environ["OPENWEBUI_API_KEY"]
    require(model_key != webui_key, "Use distinct model and OpenWebUI user/API keys")
    observe = args.live_observe or args.live_reclaim
    if observe:
        require(args.operator_config is not None and bool(args.clearance_reference), "Live device observation/reclaim needs the operator profile and renewed clearance")
        device_snapshot(args.output, "before", args.operator_config)
    for repetition in range(1, 4):
        root = args.output / f"round-{repetition}"
        raw_dir, webui_dir = root / "model", root / "openwebui"
        raw_dir.mkdir(parents=True)
        webui_dir.mkdir()
        model = Client(args.cloud_url, model_key, raw_dir)
        webui = Client(args.openwebui_url, webui_key, webui_dir, api_prefix="/api")
        api(model)  # Real health/model/auth, SSE, quality, HTTP cancel, competing slot checks.
        listed = webui.get("/api/models")
        require([row.get("id") for row in listed.get("data", [])] == [MODEL], "OpenWebUI does not expose the pinned model")
        try:
            with webui.open("/api/models", key="invalid-openwebui-user-key"):
                raise AssertionError("OpenWebUI accepted an invalid API key")
        except urllib.error.HTTPError as error:
            with error:
                require(error.code in {401, 403}, f"Unexpected OpenWebUI auth failure {error.code}")
        try:
            with webui.open("/api/chat/completions", {"model": "unapproved-model", "messages": [{"role": "user", "content": "Return ok"}], "max_tokens": 1}):
                raise AssertionError("OpenWebUI accepted a model outside the fixed allowlist")
        except urllib.error.HTTPError as error:
            with error:
                require(error.code in {400, 403, 404}, f"Unexpected unknown-model response {error.code}")
        pi(webui, args.pi)  # Pi -> OpenWebUI /api/chat/completions -> verified Cloud -> Thor.
        if observe:
            device_snapshot(root, "loaded", args.operator_config)
    if args.live_reclaim:
        require(bool(args.clearance_reference), "--live-reclaim requires the renewed clearance reference")
        reclaim(model, args.output, args.operator_config)
    return {"status": "incomplete", "scripted_checks": "passed", "route_evidence": "review_session_logs_and_effective_wiring",
            "pending": ["Review timestamped peak RAM/GPU/thermal samples and SSO sign-in/logout/refresh evidence",
                        *([] if args.live_reclaim else ["Explicit live owner-reclaim check"])]}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cloud-url", required=True, help="Origin supplied by the future verified Cloud connector; no LAN substitution")
    parser.add_argument("--openwebui-url", required=True)
    parser.add_argument("--pi", required=True)
    parser.add_argument("--operator-config", type=Path, help="Operator workstation validation profile; used only with explicit live observation/reclaim, never copied to the VM")
    parser.add_argument("--live-observe", action="store_true", help="After clearance, capture read-only device snapshots using the operator profile")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--live-reclaim", action="store_true", help="After clearance, stop only sh.wendy.inference during generation")
    parser.add_argument("--clearance-reference")
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=False)
    try:
        blockers = readiness_failures()
        if blockers:
            result = {"status": "blocked", "blockers": blockers, "checks": "not run", "route": "unverified"}
            code = 2
        else:
            result = checks(args)
            code = 3  # Scripted checks cannot replace the remaining human sign-off.
    except Exception as error:
        result = {"status": "failed", "error": f"{type(error).__name__}: {error}"}
        code = 1
    (args.output / "result.json").write_text(json.dumps(result, indent=2))
    print(json.dumps(result, indent=2))
    return code


if __name__ == "__main__":
    sys.exit(main())
