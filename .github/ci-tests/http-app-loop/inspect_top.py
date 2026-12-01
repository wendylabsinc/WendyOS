"""Check saved one-shot CLI output against the owned Linux guest and its two tasks."""
import json
import math
from pathlib import Path
import re
import subprocess
import sys


def require(ok, message):
    if not ok:
        raise ValueError(message)


def ctr(*args):
    return subprocess.check_output(
        ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", *args],
        text=True, timeout=5,
    ).splitlines()


def kernel_facts(app, state):
    names = {f"{app}_{service}": service for service in ("web", "sibling")}
    containers = {name for name in ctr("containers", "list", "-q")
                  if name == app or name.startswith(app + "_")}
    require(containers == names.keys(), f"owned container inventory: {containers}")
    services = {}
    tasks = ctr("tasks", "list")
    require(tasks and tasks[0].split() == ["TASK", "PID", "STATUS"], "missing ctr task table")
    for line in tasks[1:]:
        name, pid, status = line.split()
        if name not in names:
            continue
        require(status == "RUNNING" and int(pid) > 0, f"unexpected task: {line}")
        require(names[name] not in services, f"duplicate task: {line}")
        proc = Path("/proc") / pid
        membership, = [s[3:] for s in (proc / "cgroup").read_text().splitlines() if s.startswith("0::")]
        cg = Path("/sys/fs/cgroup") / membership.lstrip("/")
        require(pid in (cg / "cgroup.procs").read_text().splitlines(), f"{pid} outside {cg}")
        cpu = dict(line.split() for line in (cg / "cpu.stat").read_text().splitlines())
        memory = dict(line.split() for line in (cg / "memory.stat").read_text().splitlines())
        # Both HTTP servers are idle during sampling. Their charged anonymous
        # memory is part of memory.current. The lifetime peak is an upper bound.
        floor = int(memory["anon"])
        current = int((cg / "memory.current").read_text())
        peak = int((cg / "memory.peak").read_text())
        require(0 < floor <= current <= peak and int(cpu["usage_usec"]) > 0, f"invalid counters for {cg}")
        services[names[name]] = dict(pid=int(pid), cgroup=membership, anonBytes=floor,
                                     currentBytes=current, peakBytes=peak, cpuUsec=int(cpu["user_usec"]) + int(cpu["system_usec"]))
    expected = set(names.values()) if state == "running" else set()
    require(services.keys() == expected, f"expected {state} tasks: {services}")
    for key in ("pid", "cgroup"):
        require(len({s[key] for s in services.values()}) == len(services), f"shared {key}")
    total = re.search(r"^MemTotal:\s+(\d+) kB$", Path("/proc/meminfo").read_text(), re.M)
    count = len(re.findall(r"^cpu\d+ ", Path("/proc/stat").read_text(), re.M))
    require(count > 0 and int(total[1]) > 0, "missing host counters")
    return dict(cpuCount=count, memTotalBytes=int(total[1]) * 1024, services=services)


def percent(value):
    require(type(value) in (int, float) and math.isfinite(value) and 0 <= value <= 100,
            f"invalid CPU percentage {value}")
    return value


def human_bytes(amount, unit):
    # Invert the printed SI precision to an interval in bytes.
    scale = {"B": 1, "kB": 1000, "MB": 10**6, "GB": 10**9}[unit]
    require(re.fullmatch(r"\d+" if unit == "B" else r"\d+\.\d", amount), f"invalid {amount} {unit}")
    center = int(amount.replace(".", "")) * scale // (1 if unit == "B" else 10)
    require((unit == "B" or center >= scale) and (unit == "GB" or center <= 1000 * scale),
            f"wrong SI unit: {amount} {unit}")
    return center - scale // 20, center + scale // 20


def overlap(a, b):
    return max(a[0], b[0]) <= min(a[1], b[1])


def validate(app, state, before, facts, snapshot, plain):
    services = facts["services"]
    prior = before["services"]
    require(prior.keys() == services.keys(), "task membership changed while sampling")
    for name, svc in services.items():
        old = prior[name]
        require((svc["pid"], svc["cgroup"]) == (old["pid"], old["cgroup"]), f"{name} task changed")
        require(svc["cpuUsec"] >= old["cpuUsec"], f"{name} CPU counter reset")
    host = snapshot["host"]
    require(type(host["cpuCount"]) is int and host["cpuCount"] == facts["cpuCount"], "wrong host CPU count")
    total = facts["memTotalBytes"]
    require(type(host["memTotalBytes"]) is int and host["memTotalBytes"] == total, "wrong host memory")
    require(type(host["memUsedBytes"]) is int and 0 < host["memUsedBytes"] <= total, "invalid host memory usage")
    percent(host["cpuPercent"])

    bounds = {
        name: (min(prior[name]["anonBytes"], s["anonBytes"]), s["peakBytes"])
        for name, s in services.items()
    }
    group = (sum(lo for lo, _ in bounds.values()), sum(hi for _, hi in bounds.values()))
    label = app + " [group]"
    owned = [r for r in snapshot["containers"] if r["name"].split(" ")[0] == app or r["name"].startswith(app + "_")]
    require(len(owned) == 1 and owned[0]["name"] == label and owned[0]["state"] == state, f"JSON rows: {owned}")
    row = owned[0]
    require(type(row["memBytes"]) is int and group[0] <= row["memBytes"] <= group[1],
            f"group memory {row['memBytes']} outside kernel bounds {group}")
    cpu = percent(row["cpuPercent"])
    require(state == "running" or cpu == 0, "stopped group reports CPU usage")

    require("\x1b" not in plain, "unexpected terminal escapes in piped stdout")
    lines = [line.split() for line in plain.splitlines() if line.strip()]
    hostline, = [line for line in lines if line[0] == "CPU:"]
    _, cpu, mem, used, used_unit, slash, size, size_unit = hostline
    require(cpu.endswith("%") and mem == "MEM:" and slash == "/", f"malformed host line: {hostline}")
    percent(float(cpu[:-1]))
    require(overlap(human_bytes(size, size_unit), (total, total)), "wrong formatted host memory")
    require(overlap(human_bytes(used, used_unit), (1, total)), "invalid formatted host usage")
    start = lines.index(["APP", "STATE", "CPU%", "MEM"]) + 1
    table = lines[start:]
    index, = [i for i, line in enumerate(table) if line[0] == app or line[0].startswith(app + "_")]
    require(table[index][:2] == [app, "[group]"], "missing plain group")
    rows = {"group": table[index][2:]}
    for line in table[index + 1:]:
        if line[0] != "↳":
            break
        name = line[1]
        require(name not in rows, f"duplicate service {name}")
        rows[name] = line[2:]
    require(rows.keys() == {"group", "web", "sibling"}, f"plain group membership: {rows}")
    rates, memory = {}, {}
    for name, fields in rows.items():
        require(fields[0] == state, f"{name}: {fields}")
        if state == "stopped":
            require(fields[1:] == ["—", "—"], f"stopped metrics: {fields}")
        else:
            _, cpu, amount, unit = fields
            rates[name] = percent(float(cpu))
            memory[name] = human_bytes(amount, unit)
            expected = group if name == "group" else bounds[name]
            require(overlap(memory[name], expected), f"{name}: {fields} outside {expected}")
    if state == "running":
        for name, svc in services.items():
            if svc["cpuUsec"] == prior[name]["cpuUsec"]:
                require(rates[name] == 0, f"{name} reported CPU while idle")
        if all(s["cpuUsec"] == prior[n]["cpuUsec"] for n, s in services.items()):
            require(row["cpuPercent"] == 0, "group reported CPU while both tasks were idle")
        # All three plain rows come from the same sample, rounded independently.
        combined = tuple(memory["web"][i] + memory["sibling"][i] for i in (0, 1))
        require(overlap(memory["group"], combined), "group memory differs from sum of services")
        tenths = {name: round(10 * value) for name, value in rates.items()}
        require(abs(tenths["group"] - tenths["web"] - tenths["sibling"]) <= 1,
                "group CPU differs from sum of services")


if __name__ == "__main__":
    project = Path(sys.argv[1])
    state = sys.argv[2]
    facts = kernel_facts(project.name, state)
    print(json.dumps(facts), flush=True)
    if sys.argv[3] == "after":
        validate(project.name, state, json.loads((project / "kernel-before.json").read_text()),
                 facts, json.loads((project / "top.json").read_text()), (project / "top.txt").read_text())
    else:
        require(sys.argv[3] == "before", "unknown observation phase")
