"""Shared HTTP identity and private task observations for the remaining Python callers."""
import http.client
import json
from pathlib import Path
import re
import sys
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from inspect_top import ctr, require


def request(app):
    conn = http.client.HTTPConnection("127.0.0.1", app.port, timeout=2)
    try:
        conn.request("GET", "/ready")
        response = conn.getresponse()
        require(response.status == 200, f"{app.name} HTTP {response.status}")
        return app.validate(json.loads(response.read()))
    finally:
        conn.close()


class App:
    def __init__(self, name, port, instance):
        require(re.fullmatch(r"e2e-[a-f0-9-]{36}", name) and str(uuid.UUID(name[4:])) == name[4:],
                f"unexpected app name {name}")
        self.name, self.port, self.instance = name, int(port), str(uuid.UUID(instance))

    def validate(self, response):
        require(response["app"] == self.name and response["version"] == "1.0.0"
                and type(response["requests"]) is int and response["requests"] > 0,
                f"wrong HTTP response {response}")
        require(str(uuid.UUID(response["instance"])) == response["instance"], "invalid instance UUID")
        return response


def task_pids():
    lines = ctr("tasks", "list")
    require(lines and lines[0].split() == ["TASK", "PID", "STATUS"], "invalid task inventory")
    tasks = {}
    for line in lines[1:]:
        name, pid, status = line.split()
        require(name not in tasks and int(pid) > 0 and status == "RUNNING", line)
        tasks[name] = int(pid)
    return tasks
