"""Drive one real device top session against the private HTTP group and its peer."""
import errno
from importlib.metadata import version
import os
from pathlib import Path
import re
import socket
import sys
from tempfile import TemporaryDirectory
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from compose_pair import read_service
from dashboard_terminal import terminal
from inspect_top import require
from runtime_dashboard import task_pids


def meters(lines, sampled):
    cpu = next((re.fullmatch(r"CPU\([1-9]\d*\)\[[| ]*(—|\d+\.\d%)\]", line.strip())
                for line in lines if line.lstrip().startswith("CPU(")), None)
    if not cpu or (cpu[1] == "—") == sampled:
        return None
    if sampled and not 0 <= float(cpu[1][:-1]) <= 100:
        return None
    size = r"([1-9]\d*(?:\.\d)? (?:[kMG]B|B))"
    return cpu[1] if any(re.fullmatch(r"Mem\[[| ]*" + size + "/" + size + r"\]", s.strip())
                         for s in lines) else None


def table(screen, app, peer, state):
    """Read the entire table and the one highlighted name from styled terminal cells."""
    rows = []
    selected = []
    group = app + " [group]"
    expected = {group: state, "↳ web": state, "↳ sibling": state, peer: "running"}
    count = 2 if state == "running" else 1
    summary = f"Apps: 2  ● {count} running  ○ {2-count} stopped"
    lines = screen.display
    if not any(s.strip() == summary for s in lines):
        return None
    for y, line in enumerate(lines):
        left, divider, _ = line.partition("│")
        fields = left.split()
        if not divider or not fields or fields[0] == "APP":
            continue
        if fields[0] not in ("●", "○"):
            return None
        name_end = 3 if fields[1:2] == ["↳"] or fields[2:3] == ["[group]"] else 2
        name = " ".join(fields[1:name_end])
        if name not in expected or name in rows or fields[-1] != expected[name]:
            return None
        running = expected[name] == "running"
        if fields[0] != ("●" if running else "○"):
            return None
        values = fields[name_end:-1]
        if running:
            if not re.fullmatch(r"\d+\.\d \d+(?:\.\d)? (?:[kMG]B|B)", " ".join(values)):
                return None
            if float(values[0]) > 100 or (name != peer and float(values[1]) <= 0):
                return None
        elif values != ["-", "—"]:
            return None
        rows.append(name)
        if screen.buffer[y][left.index(fields[0])].bg != "default":
            selected.append(name)
    if set(rows) != expected.keys() or len(selected) != 1:
        return None
    i = rows.index(group)
    if set(rows[i + 1:i + 3]) != {"↳ web", "↳ sibling"}:
        return None
    return rows, selected[0]


def select_row(t, app, peer, state, wanted):
    def current(_):
        return table(t.screen, app, peer, state)
    rows, selected = t.until("complete owned table and selection", current)
    for _ in range(len(rows)):
        if selected == wanted:
            return
        step = 1 if rows.index(wanted) > rows.index(selected) else -1
        neighbor = rows[rows.index(selected) + step]
        t.send(b"j" if step == 1 else b"k")
        def moved(lines):
            value = current(lines)
            return value if value and value[1] == neighbor else None
        rows, selected = t.until("selection on " + neighbor, moved)
    raise ValueError(f"could not select {wanted}")


def ports(lines, app, expected):
    panel = [line.partition("│")[2].strip() for line in lines if "│" in line]
    # The panel crops its title to 34 cells, including the leading space.
    title = (" OPEN PORTS — " + app)[:34].strip()
    entries = [s.split() for s in panel[1:] if s]
    return (panel and panel[0] == title
            and sorted(entries) == sorted(["tcp", f"0.0.0.0:{port}"] for port in expected))


def service(app, port, release):
    reply = read_service(app, port)
    require(reply["version"] == release and str(uuid.UUID(reply["instance"])) == reply["instance"]
            and type(reply["requests"]) is int and reply["requests"] > 0, f"invalid HTTP identity {reply}")
    return reply


def record_visible(lines, app, role, reply):
    marker = (f"app={app} instance={reply['instance']} version={reply['version']} "
              f"request={reply['requests']}")
    prefix = r"^\s*\d{2}:\d{2}:\d{2}\s+(?:[A-Z]+\s+)?" + re.escape(f"[{app}_{role}]") + r"\s+"
    return any(re.match(prefix, line) and re.search(re.escape(marker) + r"(?:\s|$)", line) for line in lines)


def stopping_from_service(screen, app, peer):
    rows = table(screen, app, peer, "running")
    return (rows and rows[1] == "↳ web"
            and any(s.strip() in {"Stopping " + app + "…", "Stopped " + app} for s in screen.display))


def interactive(t, app, web, sibling, peer, peer_port, initial, peer_pid):
    group = app + " [group]"
    peer_id = initial[2]["instance"]
    t.forbidden = tuple(token.encode() for token in (f"app={peer}", f"[{peer}_web]", peer_id))
    def check(lines):
        for line in lines:
            require("DEVICE OFFLINE" not in line and not line.strip().startswith(
                ("Error stopping ", "Error starting ", "Logs unavailable:", "Log stream ended")),
                f"top reported a diagnostic: {line.strip()}")
    t.check = check
    t.until("initial host meters", lambda lines: meters(lines, False))
    t.until("refreshed host CPU delta and memory", lambda lines: meters(lines, True))
    select_row(t, app, peer, "running", peer)
    t.until("only peer listener", lambda lines: ports(lines, peer, [peer_port]))
    select_row(t, app, peer, "running", group)
    t.until("both group listeners", lambda lines: ports(lines, app, [web, sibling]))
    t.send(b"\r")
    t.until("selected group log stream", lambda lines:
            lines[0].strip() == "Logs: " + app and lines[1].strip() == "Following logs")
    challenge = service(peer, peer_port, "1.0.0")
    require(challenge["instance"] == peer_id and challenge["requests"] > initial[2]["requests"], "peer changed")
    for i, (role, port, release) in enumerate((("web", web, "1.0.0"), ("sibling", sibling, "sibling-v1"))):
        reply = service(app, port, release)
        require(reply["instance"] == initial[i]["instance"] and reply["requests"] > initial[i]["requests"],
                "log challenge changed service")
        t.until("fresh request " + repr(reply), lambda lines: record_visible(lines, app, role, reply))
    t.send(b"\x1b")
    select_row(t, app, peer, "running", "↳ web")
    t.send(b"x")
    # Polls can move the highlight back to the group. Bind the action status
    # to the still-highlighted service in the same frame.
    t.until("stop acknowledged on the selected web row", lambda _: stopping_from_service(t.screen, app, peer))
    t.until("stopped group and running peer", lambda _: table(t.screen, app, peer, "stopped"), seconds=25)
    for port in (web, sibling):
        with socket.socket() as probe:
            probe.settimeout(2)
            require(probe.connect_ex(("127.0.0.1", port)) == errno.ECONNREFUSED, f"listener on {port}")
    retained = service(peer, peer_port, "1.0.0")
    require(retained["instance"] == peer_id and retained["requests"] > challenge["requests"], "peer restarted")
    require(task_pids() == {peer + "_web": peer_pid}, "stop affected wrong tasks")
    select_row(t, app, peer, "stopped", group)
    t.until("stopped app ports", lambda lines: any(s.partition("│")[2].strip() == "(app is stopped)" for s in lines))
    t.send(b"s")
    t.until("running group after start", lambda _: table(t.screen, app, peer, "running"), seconds=20)


def require_recovery(peer_task, before, after, initial, final):
    require(after.keys() == before.keys() and after[peer_task] == before[peer_task],
            f"wrong task inventory or peer PID after restart: {after}")
    group_pids = {pid for name, pid in after.items() if name != peer_task}
    require(len(group_pids) == 2 and group_pids.isdisjoint(before.values()), f"reused process: {after}")
    fresh = {r["instance"] for r in final[:2]}
    require(len(fresh) == 2 and fresh.isdisjoint(r["instance"] for r in initial), f"reused HTTP identity: {final}")
    require(final[2]["instance"] == initial[2]["instance"] and final[2]["requests"] > initial[2]["requests"],
            f"peer changed after restart: {final[2]}")


def main(app, web, sibling, peer, peer_port, recording):
    for name in (app, peer):
        require(name == "e2e-" + str(uuid.UUID(name.removeprefix("e2e-"))), "invalid fixture identity")
    require(app != peer and len({web, sibling, peer_port}) == 3, "overlapping fixtures")
    endpoints = ((app, web, "1.0.0"), (app, sibling, "sibling-v1"), (peer, peer_port, "1.0.0"))
    initial = [service(*endpoint) for endpoint in endpoints]
    ids = {r["instance"] for r in initial}
    before = task_pids()
    peer_task = peer + "_web"
    tasks = {app + "_web", app + "_sibling", peer_task}
    require(len(ids) == 3 and before.keys() == tasks and len(set(before.values())) == 3, "unexpected initial inventory")
    print("Initial task and HTTP identities:", before, initial, flush=True)
    with TemporaryDirectory() as work:
        Path(work, "config.json").write_text('{"completionPromptDismissed":true}')
        env = dict(os.environ, WENDY_CONFIG_DIR=work, WENDY_RUN_NO_CLOUD_FALLBACK="1", TERM="xterm-256color",
                   COLORTERM="truecolor", COLORFGBG="15;0", WENDY_ANALYTICS="false", WENDY_NO_UPDATE_CHECK="1")
        for key in ("CI", "NO_COLOR"):
            env.pop(key, None)
        command = ["wendy", "--device", "127.0.0.1:50051", "device", "top", "--interval", "3s"]
        with terminal(command, env, recording / "device-top.pty") as t:
            interactive(t, app, web, sibling, peer, peer_port, initial, before[peer_task])
    after = task_pids()
    final = [service(*endpoint) for endpoint in endpoints]
    require_recovery(peer_task, before, after, initial, final)
    print("Restored task and HTTP identities:", after, final)


if __name__ == "__main__":
    if sys.argv[1:] == ["--check"]:
        require(sys.platform == "linux" and sys.prefix != sys.base_prefix
                and version("pyte") == "0.8.2" and version("wcwidth") == "0.2.13",
                "interactive top needs the qualified Linux dashboard Python")
    else:
        app, web, sibling, peer, peer_port, recording = sys.argv[1:]
        main(app, int(web), int(sibling), peer, int(peer_port), Path(recording))
