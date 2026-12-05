"""Read the running task PIDs for interactive top."""
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from inspect_top import ctr, require


def task_pids():
    lines = ctr("tasks", "list")
    require(lines and lines[0].split() == ["TASK", "PID", "STATUS"], "invalid task inventory")
    tasks = {}
    for line in lines[1:]:
        name, pid, status = line.split()
        require(name not in tasks and int(pid) > 0 and status == "RUNNING", line)
        tasks[name] = int(pid)
    return tasks
