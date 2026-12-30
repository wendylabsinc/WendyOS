"""Bounded compute inventory. Never installs tools or changes GPU workloads."""

import csv
import io
import json
import os
import shutil
import socket
import subprocess
from pathlib import Path


def query(arguments):
    try:
        p = subprocess.run(
            arguments, capture_output=True, text=True, timeout=4, check=False
        )
        if p.returncode:
            return None, p.stderr.strip()[:200] or "query failed"
        return list(csv.reader(io.StringIO(p.stdout.strip()))), None
    except (OSError, subprocess.TimeoutExpired) as exc:
        return None, str(exc)[:200]


def number(value):
    try:
        return float(value.strip().split()[0])
    except (ValueError, IndexError):
        return None


def add_amd_status(root, out, warnings):
    """Include AMD DRM counters and KFD clients without reading process command lines."""

    def counter(path):
        try:
            raw = path.read_bytes().strip()
            if raw.isdigit() and len(raw) <= 19:
                value = int(raw)
                if value < 2**63:
                    return value
        except OSError:
            pass
        return None

    # Never use a subset of adapters to declare a host idle. KFD does not
    # account for the other vendors on a mixed host.
    rows = []
    mixed = bool(out["gpus"] or out["gpu_processes"])
    try:
        cards = [
            p
            for p in (root / "class/drm").iterdir()
            if p.name.startswith("card") and p.name[4:].isdecimal()
        ]
    except OSError:
        return
    for card in sorted(cards, key=lambda p: int(p.name[4:])):
        dev = card / "device"
        try:
            vendor = (dev / "vendor").read_bytes().strip().lower()
        except OSError:
            vendor = None
        if vendor != b"0x1002":
            mixed = True
            continue
        load = counter(dev / "gpu_busy_percent")
        used = counter(dev / "mem_info_vram_used")
        total = counter(dev / "mem_info_vram_total")
        if not total or (used is not None and used > total):
            used = total = None
        rows.append(
            {
                "uuid": None,
                "name": "AMD " + card.name,
                "utilization_percent": load
                if load is not None and load <= 100
                else None,
                "memory_used_mib": None if used is None else used / 1048576,
                "memory_total_mib": None if total is None else total / 1048576,
            }
        )
    if not rows:
        return
    if not mixed:
        # An AMD-only host needs no NVIDIA utility.
        warnings.clear()

    # KFD publishes one directory per process, across all AMD devices.
    clients = []
    count = 0
    try:
        with os.scandir(root / "class/kfd/kfd/proc") as entries:
            for entry in entries:
                if (
                    count >= 4096
                    or not entry.name.isdecimal()
                    or not 0 < int(entry.name) < 2**31
                    or not entry.is_dir(follow_symlinks=False)
                ):
                    count = None
                    break
                count += 1
                if count <= 8:
                    clients.append(
                        {"pid": int(entry.name), "name": None, "memory_mib": None}
                    )
    except OSError:
        count = None

    loads = [row["utilization_percent"] for row in rows]
    if count is None or None in loads:
        warnings.append("Incomplete AMD DRM utilization or KFD process inventory")
    if len(rows) + len(out["gpus"]) > 8 or len(out["gpu_processes"]) + (count or 0) > 8:
        warnings.append("GPU detail limited to eight records")
    if mixed:
        warnings.append("Mixed GPU inventory, total compute process count unknown")
        count = None
    if out["gpu_state"] == "busy" or clients or any(loads):
        out["gpu_state"] = "busy"
    elif count == 0 and None not in loads:
        out["gpu_state"] = "idle"
    else:
        out["gpu_state"] = "unknown"
    out["gpus"] = (out["gpus"] + rows)[:8]
    out["gpu_processes"] = (out["gpu_processes"] + clients)[:8]
    out["gpu_process_count"] = count


def main():
    gpus, error = query(
        [
            "nvidia-smi",
            "--query-gpu=uuid,name,utilization.gpu,memory.used,memory.total",
            "--format=csv,noheader,nounits",
        ]
    )
    processes, process_error = query(
        [
            "nvidia-smi",
            "--query-compute-apps=pid,process_name,used_memory",
            "--format=csv,noheader,nounits",
        ]
    )
    rows = []
    for row in (gpus or [])[:8]:
        if len(row) != 5:
            continue
        rows.append(
            {
                "uuid": row[0].strip(),
                "name": row[1].strip(),
                "utilization_percent": number(row[2]),
                "memory_used_mib": number(row[3]),
                "memory_total_mib": number(row[4]),
            }
        )
    active = []
    for row in (processes or [])[:8]:
        if len(row) != 3:
            continue
        active.append(
            {
                "pid": int(row[0]) if row[0].strip().isdigit() else None,
                "name": row[1].strip()[:160],
                "memory_mib": number(row[2]),
            }
        )
    out = {
        "hostname": socket.gethostname(),
        "cpu_count": os.cpu_count(),
        "gpus": rows,
        "gpu_processes": active,
        "gpu_process_count": None if processes is None else len(processes),
        "gpu_state": "unknown"
        if processes is None or not rows
        else "busy"
        if processes
        else "idle",
    }
    try:
        mem = {}
        with open("/proc/meminfo") as f:
            for line in f:
                name, value = line.split(":", 1)
                if name in ["MemTotal", "MemAvailable"]:
                    mem[name] = int(value.strip().split()[0]) * 1024
        out["memory"] = {
            "total_bytes": mem.get("MemTotal"),
            "available_bytes": mem.get("MemAvailable"),
        }
    except (OSError, ValueError):
        out["memory"] = {"status": "unknown"}
    disk = shutil.disk_usage("/")
    out["disk"] = {"total_bytes": disk.total, "available_bytes": disk.free}
    warnings = [v for v in [error, process_error] if v]
    if len(gpus or []) > 8 or len(processes or []) > 8:
        warnings.append(
            "GPU detail limited to eight records; total process count retained"
        )
    add_amd_status(Path("/sys"), out, warnings)
    if warnings:
        out["warnings"] = warnings
    print("WENDY_JOB " + json.dumps(out, separators=(",", ":")), flush=True)


if __name__ == "__main__":
    main()
