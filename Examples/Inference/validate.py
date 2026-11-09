#!/usr/bin/env python3
"""Real endpoint/Pi checks. No model emulation; every failed check exits nonzero."""
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

from http_transport import open_request

ROOT = Path(__file__).resolve().parent
PINS = json.loads((ROOT / "pins.json").read_text())
MODEL = PINS["model"]["alias"]


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def events(response):
    """Parse SSE frames, including multiline data, and reject truncated streams."""
    data = []
    size = 0
    for raw in response:
        size += len(raw)
        require(size <= 4 * 1024 * 1024, "SSE evidence exceeds 4 MiB")
        line = raw.decode("utf-8").rstrip("\r\n")
        if not line:
            if not data:
                continue
            payload = "\n".join(data)
            data = []
            if payload == "[DONE]":
                return
            row = json.loads(payload)
            require(isinstance(row, dict) and "error" not in row, f"SSE error: {row}")
            yield row
        elif line.startswith("data:"):
            data.append(line[5:].lstrip(" "))
        else:
            require(line.startswith((":", "event:", "id:", "retry:")), f"Unexpected SSE line: {line}")
    raise ValueError("SSE ended without [DONE]")


class Client:
    def __init__(self, base, key, output, api_prefix="/v1"):
        parsed = urllib.parse.urlsplit(base)
        require(parsed.scheme in {"http", "https"} and parsed.hostname and not parsed.username and not parsed.password
                and (parsed.scheme == "https" or parsed.hostname == "127.0.0.1") and parsed.path in ("", "/"),
                "Use an HTTPS origin or loopback diagnostic endpoint; this does not prove a Cloud route")
        self.base, self.key, self.output = base.rstrip("/"), key, output
        self.counter = 0
        self.api_prefix = api_prefix
        self.evidence_lock = threading.Lock()

    def open(self, path, body=None, key=None, timeout=120):
        request = urllib.request.Request(self.base + path,
            data=None if body is None else json.dumps(body).encode(),
            headers={"Authorization": "Bearer " + (self.key if key is None else key), "Content-Type": "application/json"})
        request_id = str(uuid.uuid4())
        request.add_header("X-Request-ID", request_id)
        started = time.monotonic()
        try:
            response = open_request(request, timeout=timeout)
        except urllib.error.HTTPError as error:
            self.record_transport(path, request_id, error.code, error.headers, started)
            raise
        self.record_transport(path, request_id, response.status, response.headers, started)
        return response

    def record_transport(self, path, request_id, status, headers, started):
        row = {"path": path, "client_request_id": request_id, "status": status,
               "header_seconds": time.monotonic() - started,
               "server_request_id": headers.get("x-request-id"), "traceparent": headers.get("traceparent")}
        with self.evidence_lock, (self.output / "transport.jsonl").open("a") as file:
            file.write(json.dumps(row) + "\n")

    def get(self, path):
        with self.open(path, timeout=10) as response:
            return json.load(response)

    def body(self, prompt, **extra):
        return {"model": MODEL, "messages": [{"role": "user", "content": prompt}],
                "temperature": 0, "max_tokens": 256, "stream": True, **extra}

    def complete(self, prompt, **extra):
        started = time.monotonic()
        rows, text, finished, first = [], [], None, None
        try:
            with self.open(self.api_prefix + "/chat/completions", self.body(prompt, **extra)) as response:
                require(response.headers.get_content_type() == "text/event-stream", "Expected SSE content type")
                for row in events(response):
                    rows.append(row)
                    for choice in row.get("choices", []):
                        delta = choice.get("delta", {}).get("content")
                        if delta:
                            first = first or time.monotonic()
                            text.append(delta)
                        if choice.get("finish_reason"):
                            finished = choice["finish_reason"]
        finally:
            evidence = {"events": rows, "text": "".join(text), "finish_reason": finished,
                        "seconds": time.monotonic() - started,
                        "first_text_seconds": None if first is None else first - started}
            with self.evidence_lock:
                self.counter += 1
                (self.output / f"http-{self.counter}.json").write_text(json.dumps(evidence, indent=2))
        require(finished == "stop" and text, f"Incomplete generation: {evidence}")
        return "".join(text)

    def slots(self, busy):
        rows = self.get("/slots")
        require(isinstance(rows, list) and len(rows) == 1, f"Expected one slot: {rows}")
        require(type(rows[0].get("is_processing")) is bool, f"Missing slot state: {rows}")
        return rows[0]["is_processing"] is busy

    def idle(self):
        started = time.monotonic()
        while time.monotonic() - started < 10:
            if self.slots(False):
                return
            time.sleep(0.1)
        raise AssertionError("Slot did not become idle within 10s")

    def long_request(self):
        response = self.open(self.api_prefix + "/chat/completions", self.body(
            "Write the integers starting from 1, one per line. Continue for 1000 lines.",
            max_tokens=2048, ignore_eos=True))
        try:
            for row in events(response):
                if any(c.get("delta", {}).get("content") for c in row.get("choices", [])):
                    require(self.slots(True), "Generation never occupied the slot")
                    return response
            raise AssertionError("Long request generated no content")
        except BaseException:
            response.close()
            raise


def api(client):
    require(client.get("/health").get("status") == "ok", "Server not healthy")
    listed = client.get(client.api_prefix + "/models")
    require([row.get("id") for row in listed.get("data", [])] == [MODEL], "Unexpected serving model alias")
    props = client.get("/props")
    (client.output / "props.json").write_text(json.dumps(props, indent=2))
    require(props.get("total_slots") == 1, "Incorrect slot configuration")
    try:
        with client.open(client.api_prefix + "/models", key="wrong-pilot-key"):
            raise AssertionError("Invalid API key accepted")
    except urllib.error.HTTPError as error:
        with error:
            require(error.code == 401, f"Wrong unauthorized status: {error.code}")
    try:
        with client.open(client.api_prefix + "/chat/completions", {"model": MODEL, "messages": "invalid"}):
            raise AssertionError("Malformed request accepted")
    except urllib.error.HTTPError as error:
        with error:
            require(error.code == 400, f"Wrong invalid-request status: {error.code}")
            require(bool(error.read()), "Invalid request lost error detail")

    tasks = [
        ("Extract the owner, deadline and quantity as JSON with exactly keys owner, deadline, quantity. "
         "No other text. Ticket: owner Mira; deadline 2026-11-12; quantity 7.",
         {"owner": "Mira", "deadline": "2026-11-12", "quantity": 7}),
        ("Summarize this incident as JSON with exactly keys cause, impact, action. Each value must be "
         "the exact phrase from this note. No other text. Cause: loose cable. Impact: 3 missed scans. "
         "Action: replace cable.",
         {"cause": "loose cable", "impact": "3 missed scans", "action": "replace cable"}),
        ("Produce JSON with exactly keys total and urgent_ids. Sum amounts and list IDs whose priority "
         "is urgent in input order. No other text. Items: A amount 12 priority normal; B amount 9 "
         "priority urgent; C amount 4 priority urgent.", {"total": 25, "urgent_ids": ["B", "C"]}),
    ]
    for prompt, expected in tasks:
        actual = json.loads(client.complete(prompt))
        require(actual == expected, f"Task quality failure: expected {expected}, received {actual}")
    client.idle()
    response = client.long_request()
    response.close()  # Drop the actual streaming connection.
    client.idle()
    require(json.loads(client.complete('Return exactly {"ok":true}')) == {"ok": True}, "Recovery failed")

    response = client.long_request()
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
            second = pool.submit(client.complete, 'Return exactly {"ok":true}')
            try:
                time.sleep(0.5)
                require(not second.done() and client.slots(True), "Second request did not queue behind occupied slot")
            finally:
                response.close()
            require(json.loads(second.result(timeout=30)) == {"ok": True}, "Queued request failed")
    finally:
        response.close()
    client.idle()


def check_pi(rows, receipt):
    updates = [i for i, e in enumerate(rows) if e.get("type") == "message_update"
               and e.get("assistantMessageEvent", {}).get("type") == "text_delta"]
    ends = [(i, e) for i, e in enumerate(rows) if e.get("type") == "tool_execution_end"]
    require(len(ends) == 1, "Expected exactly one completed Pi tool")
    end, tool = ends[0]
    require(tool.get("toolName") == "pilot_inventory" and tool.get("isError") is False,
            f"Pi tool failed: {tool}")
    starts = [e for e in rows[:end] if e.get("type") == "tool_execution_start"]
    require(len(starts) == 1 and starts[0].get("args") == {"item": "widget"}
            and starts[0].get("toolCallId") == tool.get("toolCallId"), "Pi tool start/end mismatch")
    result = json.loads(tool["result"]["content"][0]["text"])
    require(result == {"item": "widget", "count": 17, "receipt": receipt}, "Pi tool result mismatch")
    assistant = [(i, e["message"]) for i, e in enumerate(rows) if e.get("type") == "message_end"
                 and e.get("message", {}).get("role") == "assistant"]
    require(assistant, "No Pi assistant completion")
    for _, message in assistant:
        require(message.get("stopReason") not in ("error", "aborted", "length"), f"Pi model failed: {message}")
    final_index, final = assistant[-1]
    require(final_index > end and final.get("stopReason") == "stop", "Missing model completion after tool result")
    require(any(end < index < final_index for index in updates), "No Pi text streaming after tool result")
    text = "".join(c["text"] for c in final.get("content", []) if c.get("type") == "text")
    require(json.loads(text) == result, f"Pi final answer did not use the actual tool result: {text}")


def pi(client, binary):
    version_result = subprocess.run([binary, "--version"], capture_output=True, text=True, timeout=10, check=True)
    version = (version_result.stdout + version_result.stderr).strip()
    require(version == "0.73.1", f"Expected pinned Pi 0.73.1, received {version}")
    receipt = secrets.token_hex(8)
    with tempfile.TemporaryDirectory(prefix="inference-pi-") as directory:
        profile = Path(directory) / "profile"
        profile.mkdir()
        (profile / "settings.json").write_text(json.dumps({"compaction": {"enabled": False}, "retry": {"enabled": False}}))
        model = {"id": MODEL, "name": MODEL, "reasoning": False, "input": ["text"],
                 "contextWindow": 8192, "maxTokens": 512,
                 "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0}}
        provider = {"baseUrl": client.base + client.api_prefix, "api": "openai-completions",
                    "apiKey": "PILOT_CLIENT_API_KEY", "models": [model],
                    "compat": {"supportsDeveloperRole": False, "supportsReasoningEffort": False,
                               "supportsStore": False, "supportsStrictMode": False, "maxTokensField": "max_tokens"}}
        (profile / "models.json").write_text(json.dumps({"providers": {"inference-pilot": provider}}))
        env = {k: v for k, v in os.environ.items() if k in {"PATH", "TMPDIR", "LANG"}}
        env.update(PI_CODING_AGENT_DIR=str(profile), PI_OFFLINE="1", PI_TELEMETRY="0",
                   PILOT_CLIENT_API_KEY=client.key, PILOT_RECEIPT=receipt)
        args = [binary, "--mode", "json", "--print", "--no-session", "--no-builtin-tools",
                "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files",
                "--extension", str(ROOT / "pilot-tool.ts"), "--provider", "inference-pilot", "--model", MODEL,
                "--thinking", "off", "--system-prompt", "Use the supplied tool when requested. Return only the requested JSON.",
                "Call pilot_inventory for widget exactly once. Then return the tool result as JSON with exactly "
                "keys item, count, receipt and its actual values. No markdown, no extra text."]
        with (client.output / "pi.jsonl").open("w") as output, (client.output / "pi.stderr").open("w") as error:
            result = subprocess.run(args, cwd=directory, env=env, stdout=output, stderr=error, timeout=120)
        require(result.returncode == 0, f"Pi exited {result.returncode}; inspect pi.stderr")
    rows = [json.loads(line) for line in (client.output / "pi.jsonl").read_text().splitlines() if line.strip()]
    check_pi(rows, receipt)


def stopped(client):
    # Direct diagnostic only: a Cloud connector may keep its listener after the app stops.
    try:
        with client.open(client.api_prefix + "/models", timeout=3):
            raise AssertionError("Stopped app still serves inference")
    except urllib.error.HTTPError as error:
        error.close()
        raise AssertionError("Stopped app still has an HTTP listener") from error
    except urllib.error.URLError as error:
        require(isinstance(error.reason, ConnectionRefusedError), f"Expected connection refusal, received: {error}")
    except ConnectionRefusedError:
        pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("check", choices=["api", "pi", "stopped"])
    parser.add_argument("--url", default="http://127.0.0.1:18090")
    parser.add_argument("--pi", default="pi")
    parser.add_argument("--api-prefix", choices=["/v1", "/api"], default="/v1")
    parser.add_argument("--output", type=Path, required=True, help="New evidence directory outside the checkout")
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=False)
    try:
        key = os.environ["INFERENCE_API_KEY"]
        require(len(key) >= 32, "Set the dedicated pilot key")
        client = Client(args.url, key, args.output, args.api_prefix)
        if args.check == "api":
            api(client)
        elif args.check == "pi":
            pi(client, str(Path(args.pi).resolve()) if "/" in args.pi else args.pi)
        else:
            stopped(client)
        result = {"check": args.check, "status": "passed", "route": "unverified_diagnostic", "python": sys.version}
    except Exception as error:
        result = {"check": args.check, "status": "failed", "error": f"{type(error).__name__}: {error}"}
        (args.output / "result.json").write_text(json.dumps(result, indent=2))
        print(json.dumps(result), file=sys.stderr)
        return 1
    (args.output / "result.json").write_text(json.dumps(result, indent=2))
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
