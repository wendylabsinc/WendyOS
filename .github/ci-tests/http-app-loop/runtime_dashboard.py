"""Observe the real TUI, owned HTTP processes and private containerd tasks."""
import errno
import http.client
import json
import math
import os
from pathlib import Path
import re
import socket
import sys
from tempfile import TemporaryDirectory
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from compose_pair import read_service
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


ROS_HELPER = "wendy-ros2-system-cli"
ROS_INSPECTOR_VERSION = "sha256:eed8ef1cd1cad7e70b0481859e72fa8d21f5c0da420b77d0c21e642e54ab557c"


def dashboard_tasks(app_tasks):
    tasks = task_pids()
    require(tasks.keys() - {ROS_HELPER} == app_tasks and len(set(tasks.values())) == len(tasks),
            f"unexpected dashboard task inventory {tasks}")
    if ROS_HELPER not in tasks:
        return tasks, None

    # Campaign source discovery can leave the Agent's system inspector running.
    # It has no app owner. Bind the container identity as well as its running PID.
    info = json.loads("\n".join(ctr("containers", "info", ROS_HELPER)))
    created = info["CreatedAt"]
    labels = {key: value for key, value in info["Labels"].items() if key.startswith("sh.wendy/")}
    require(info["ID"] == info["SnapshotKey"] == ROS_HELPER and info["Snapshotter"] == "overlayfs"
            and info["Image"] == "ghcr.io/wendylabsinc/wendy-ros2-inspector@" + ROS_INSPECTOR_VERSION
            and info["Spec"]["process"]["args"] == ["sleep", "infinity"] and isinstance(created, str) and created
            and labels == {"sh.wendy/ros2.system-cli": "humble", "sh.wendy/ros2.rmw": "rmw_fastrtps_cpp",
                           "sh.wendy/ros2.inspector.version": ROS_INSPECTOR_VERSION},
            "unexpected ROS system inspector identity")
    return tasks, created


def panes(lines):
    return [tuple(line.split("│", 1)) for line in lines if "│" in line]


def metrics(lines):
    left = [a.strip() for a, _ in panes(lines)]
    result = {}
    for i, label in enumerate(left[:-1]):
        match = re.fullmatch(r"\d\d:\d\d:\d\d (container\.(?:cpu|memory)\.usage)", label)
        if not match:
            continue
        name = match[1]
        value = left[i + 1].split()
        # Reads may end halfway through a number or unit. Only a complete
        # numeric pair can satisfy the deadline; on timeout we record the screen.
        if len(value) != 2 or name in result:
            return None
        try:
            number = float(value[0])
        except ValueError:
            return None
        if not math.isfinite(number) or number < 0:
            return None
        if name == "container.memory.usage":
            if number == 0 or value[1] != "By":
                return None
        elif value[1] != "s":
            return None
        result[name] = value
    return result if len(result) == 2 else None


def exclude_peer(lines, peer):
    for _, log in panes(lines):
        require(peer.name not in log and peer.instance not in log, "peer log in selected dashboard")


def dashboard(t, target, peer):
    t.check = lambda lines: exclude_peer(lines, peer)
    t.forbidden = tuple(s.encode() for s in (f"app={peer.name}", f"[{peer.name}_web]", peer.instance))
    t.until("selected running app and dashboard navigation", lambda lines:
            any(target.name in left and "RUNNING" in left for left, _ in panes(lines))
            and any("G/g end/start" in row for row in lines))
    # The poller samples real cgroups every 15 seconds. The two full metric
    # records must arrive before issuing the fresh log challenges.
    print("Metrics:", t.until("selected container CPU and memory samples", metrics, 35))
    other = request(peer)
    chosen = request(target)
    require(other["instance"] == peer.instance and chosen["instance"] == target.instance, "changed HTTP instance")
    marker = f"app={target.name} instance={target.instance} version=1.0.0 request={chosen['requests']}"
    t.until("fresh selected HTTP request", lambda lines: any(
        f"[{target.name}]" in right and re.search(re.escape(marker) + r"(?!\d)", right) for _, right in panes(lines)))
    print("Selected request:", marker, "excluded peer request:", other)
    # Fill more than one viewport. Each read makes two genuine, numbered log records.
    for _ in range(14):
        last = request(target)
        require(last["instance"] == target.instance, "target changed while filling viewport")
    def requests(lines):
        return tuple(int(n) for _, right in panes(lines)
                     for n in re.findall(r"request=(\d+)", right))
    # The model may have two log rows below the current visible window.
    end = t.until("tail of the new request series", lambda lines:
                  requests(lines) if last["requests"] - 1 in requests(lines) else None)
    t.send(b"g")
    start = t.until("start of log history", lambda lines:
                    requests(lines) if requests(lines) and max(requests(lines)) < max(end) else None)
    t.send(b"\x1b[B")
    t.until("scroll down one row", lambda lines: requests(lines) != start and requests(lines))
    t.send(b"\x1b[A")
    t.until("scroll back to first row", lambda lines: requests(lines) == start)
    t.send(b"G")
    t.until("return to live tail", lambda lines: max(requests(lines), default=0) >= max(end))
    divider = t.until("original log pane", lambda lines: next((len(a) for a,b in panes(lines) if "LOGS" in b), None))
    t.resize(330, 25)
    t.until("redraw at the resized width", lambda lines:
            any(len(a) < divider and "LOGS" in b for a,b in panes(lines)) and metrics(lines))


def row_states(lines, target, peer):
    # The Name column elides long IDs. Only accept exactly our two rows.
    # The full, untruncated confirmation below binds the cursor before a mutation.
    counts = [m.groups() for line in lines if (m := re.search(
        r"^\s*2 apps\s+● ([0-2]) running\s+○ ([0-2]) stopped\b", line))]
    rows = []
    for line in lines:
        row = re.match(r"^\s*(>?)\s*([●○↻])\s+(\S+)", line)
        if row and row[3] != "↳":
            name = re.fullmatch(r"(e2e-[a-f0-9-]+)(?:…|\.{3})?", row[3])
            if not name or row.end() == len(line) or row[2] == "↻":
                return []
            prefix = name[1]
            matches = [app for app in (target, peer) if len(prefix) >= 16 and app.startswith(prefix)]
            if len(matches) != 1:
                return []
            rows.append((matches[0], row[1] == ">", row[2]))
    if len(rows) != 2 or {r[0] for r in rows} != {target, peer} or sum(r[1] for r in rows) != 1:
        return []
    running = sum(row[2] == "●" for row in rows)
    return rows if counts == [(str(running), str(2 - running))] else []


def operate(t, target, peer, expected, key):
    states = {target.name: expected, peer.name: "●"}
    def ready(lines):
        rows = row_states(lines, target.name, peer.name)
        return rows if {name: icon for name, _, icon in rows} == states else None
    rows = t.until(f"owned app rows {states}", ready)
    index = next(i for i,r in enumerate(rows) if r[0] == target.name)
    if not rows[index][1]:
        t.send(b"\x1b[B" if index else b"\x1b[A")
    def selected(lines):
        return any(name == target.name and cursor for name, cursor, _ in (ready(lines) or []))
    t.until("target row highlighted", selected)
    t.send(b"r")
    prompt = f"Remove {target.name}? [y/N]"
    t.until("full selected ID in confirmation", lambda lines: selected(lines) and any(prompt in s for s in lines))
    t.send(b"n")
    t.until("confirmation dismissed on target", lambda lines: selected(lines) and all(prompt not in s for s in lines))
    print("Dismissed", prompt, "sending", key.decode(), "to highlighted", target.name)
    t.send(key)


def main(target, peer, recording):
    from dashboard_terminal import terminal

    require(target.name != peer.name and target.port != peer.port and target.instance != peer.instance,
            "dashboard requires two independent owned apps")
    peer_key = peer.name + "_web"
    names = {target.name, peer_key}
    before, inspector = dashboard_tasks(names)
    unaffected = before.copy()
    del unaffected[target.name]
    command = ["wendy", "--device", "127.0.0.1:50051"]
    with TemporaryDirectory() as work:
        Path(work, "config.json").write_text('{"completionPromptDismissed":true}')
        env = dict(os.environ, WENDY_CONFIG_DIR=work, WENDY_RUN_NO_CLOUD_FALLBACK="1",
                   TERM="xterm-256color", NO_COLOR="1", COLORFGBG="15;0",
                   WENDY_ANALYTICS="false", WENDY_NO_UPDATE_CHECK="1")
        env.pop("CI", None)
        with terminal(command + ["device", "dashboard", "--app", target.name], env, recording / "dashboard.pty") as t:
            dashboard(t, target, peer)
        require(dashboard_tasks(names) == (before, inspector)
                and all(request(a)["instance"] == a.instance for a in (target, peer)),
                "dashboard quit changed a serving process")
        with terminal(command + ["device", "apps", "list"], env, recording / "app-list.pty") as t:
            def check_list(lines):
                require(not any(re.match(r"^\s*(?:Error:|Poll (?:error|notice):)", row) for row in lines),
                        "app list reported a diagnostic")
            t.check = check_list
            operate(t, target, peer, "●", b"x")
            def stopped(lines):
                return {n: state for n, _, state in row_states(lines, target.name, peer.name)} == {
                    target.name: "○", peer.name: "●"}
            # Allow the Agent's 10s TERM grace, 5s kill wait and the next inventory refresh.
            t.until("stopped target and running peer", stopped, seconds=25)
            with socket.socket() as probe:
                probe.settimeout(2)
                require(probe.connect_ex(("127.0.0.1", target.port)) == errno.ECONNREFUSED, "target port still open")
            require(dashboard_tasks({peer_key}) == (unaffected, inspector)
                    and request(peer)["instance"] == peer.instance,
                    "wrong task or peer changed after stop")
            operate(t, target, peer, "○", b"s")
            t.until("both rows running after start", lambda lines:
                    [r[2] for r in row_states(lines, target.name, peer.name)] == ["●", "●"])
        after, final_inspector = dashboard_tasks(names)
        new = target.validate(read_service(target.name, target.port))
        require(after == {**unaffected, target.name: after[target.name]} and final_inspector == inspector
                and after[target.name] != before[target.name]
                and new["instance"] != target.instance and request(peer)["instance"] == peer.instance,
                "start did not replace only the selected process")
        print("Task PIDs before and after:", before, after, "new HTTP instance:", new["instance"])


if __name__ == "__main__":
    main(App(*sys.argv[1:4]), App(*sys.argv[4:7]), Path(sys.argv[7]))
