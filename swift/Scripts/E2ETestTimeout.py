"""Own the local POSIX test command through the runner deadline."""
import ctypes
import errno
import json
import os
import secrets
import select
import signal
import subprocess
import struct
import sys
import time
from pathlib import Path


def process_table():
    rows = subprocess.check_output(
        ["/bin/ps", "-ax", "-o", "pid=,ppid=,uid=,stat="], text=True, timeout=3
    )
    return {int(pid): (int(parent), int(uid), state)
            for pid, parent, uid, state in (line.split() for line in rows.splitlines())}


if sys.platform == "darwin":
    libc = ctypes.CDLL("/usr/lib/libSystem.B.dylib", use_errno=True)
    libproc = ctypes.CDLL("/usr/lib/libproc.dylib")
    task_self = ctypes.c_uint.in_dll(libc, "mach_task_self_").value

    def identity(pid):
        # A Mach task name port permits reading TASK_AUDIT_TOKEN. Its pidversion
        # lets the kernel reject a signal if the PID has since been recycled.
        port = ctypes.c_uint()
        if libc.task_name_for_pid(task_self, pid, ctypes.byref(port)):
            return None
        try:
            token = (ctypes.c_uint * 8)()
            count = ctypes.c_uint(len(token))
            if libc.task_info(port, 15, token, ctypes.byref(count)) == 0:
                return tuple(token)
        finally:
            libc.mach_port_deallocate(task_self, port)

    def send(handle, sig):
        token = (ctypes.c_uint * 8)(*handle)
        error = libproc.proc_signal_with_audittoken(token, sig)
        if error not in (0, errno.ESRCH):
            raise OSError(error, os.strerror(error))

    def parent_of(pid):
        # PROC_PIDT_SHORTBSDINFO returns struct proc_bsdshortinfo.
        info = (ctypes.c_uint * 16)()
        if libproc.proc_pidinfo(pid, 13, 0, info, ctypes.sizeof(info)) == ctypes.sizeof(info):
            return info[1]

    def matches(pid, handle):
        return identity(pid) == handle

    def birth_ids(pid):
        # Darwin PROC_PIDUNIQIDENTIFIERINFO: executable UUID followed by
        # unique IDs of the process and its parent at fork. The latter survives
        # reparenting to launchd. These IDs never authorize a PID-only signal.
        info = ctypes.create_string_buffer(56)
        if libproc.proc_pidinfo(pid, 17, 0, info, len(info)) == len(info):
            return struct.unpack_from("=QQ", info, 16)
        return None, None

    def marked_orphan(pid, marker):
        # A TERM handler can fork and exit between samples. Darwin reparents
        # its children to launchd. Only check newly observed same-user orphans.
        mib = (ctypes.c_int * 3)(1, 49, pid)  # CTL_KERN, KERN_PROCARGS2
        data = ctypes.create_string_buffer(os.sysconf("SC_ARG_MAX"))
        size = ctypes.c_size_t(len(data))
        if libc.sysctl(mib, 3, data, ctypes.byref(size), None, 0):
            return False
        argc = int.from_bytes(data.raw[:4], sys.byteorder, signed=True)
        _, _, args = data.raw[4:size.value].partition(b"\0")
        fields = args.lstrip(b"\0").split(b"\0")
        return marker in fields[argc:]

else:
    def identity(pid):
        try:
            return os.pidfd_open(pid)
        except ProcessLookupError:
            return None

    def parent_of(pid):
        try:
            stat = Path(f"/proc/{pid}/stat").read_bytes()
        except (FileNotFoundError, ProcessLookupError):
            return None
        return int(stat.rsplit(b")", 1)[1].split()[1])

    def matches(pid, handle):
        poller = select.poll()
        poller.register(handle, select.POLLIN)
        return not poller.poll(0)

    def send(handle, sig):
        try:
            signal.pidfd_send_signal(handle, sig)
        except ProcessLookupError:
            pass


def prepare():
    if sys.platform == "darwin":
        # Existing launchd children predate our command. Remember identities,
        # so PID recycling cannot exclude a future orphan from inspection.
        return {pid: identity(pid) for pid, (ppid, uid, state) in process_table().items()
                if ppid == 1 and uid == os.getuid() and "Z" not in state}
    # Arm adoption before launch. A middle process can exit even before the
    # deadline and leave a child outside the Swift driver's session.
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.prctl(36, 1, 0, 0, 0):  # PR_SET_CHILD_SUBREAPER
        raise OSError(ctypes.get_errno(), "enabling child subreaper")
    return {}


def drain(process, marker, previous_orphans, receipt, grace=30):
    linux = sys.platform != "darwin"
    owned = {}
    darwin_birth_ids = set()
    initially_stopped = set()
    sent = set()
    unverified = set()

    def refresh():
        unverified.clear()
        if linux:
            while True:
                try:
                    if os.waitpid(-1, os.WNOHANG)[0] == 0:
                        break
                except ChildProcessError:
                    break
        table = process_table()
        for pid, handle in list(owned.items()):
            # The handle remains bound to the original task across PID reuse.
            if pid not in table or "Z" in table[pid][2] or not matches(pid, handle):
                if linux:
                    os.close(handle)
                del owned[pid]
                sent.discard(pid)
                initially_stopped.discard(pid)
        # Walk from recorded parents as well as the wrapper's direct children.
        # Validate the parent link AFTER opening the signal handle, then
        # verify the parent handle too. ps alone is never authority to signal.
        children = {}
        for pid, (parent, uid, state) in table.items():
            if "Z" not in state:
                children.setdefault(parent, []).append(pid)
        queue = list(owned) + [os.getpid()]
        if not linux:
            queue.append(1)
        seen = set()
        while queue:
            parent = queue.pop()
            if parent in seen:
                continue
            seen.add(parent)
            for pid in children.get(parent, ()):
                if pid in owned or pid == os.getpid():
                    continue
                _, uid, state = table[pid]
                launchd = not linux and parent == 1
                if launchd and uid != os.getuid():
                    continue
                handle = identity(pid)
                if handle is None:
                    if not launchd and parent_of(pid) == parent:
                        unverified.add(pid)
                    continue
                valid = parent_of(pid) == parent
                if not linux:
                    birth, original_parent = birth_ids(pid)
                if valid and launchd:
                    # The unreaped driver's PID pins its private session ID.
                    # Other sessions retain the parent-at-fork ID. The marker
                    # also covers an intermediate parent gone before collection.
                    if previous_orphans.get(pid) == handle:
                        continue
                    try:
                        in_session = os.getsid(pid) == process.pid
                    except ProcessLookupError:
                        in_session = False
                    valid = in_session or original_parent in darwin_birth_ids or marked_orphan(pid, marker)
                elif valid and parent != os.getpid():
                    valid = matches(parent, owned[parent])
                if not valid or not matches(pid, handle):
                    if linux:
                        os.close(handle)
                    continue
                if not linux and birth is not None:
                    darwin_birth_ids.add(birth)
                owned[pid] = handle
                if "T" in state:
                    initially_stopped.add(pid)
                queue.append(pid)
        return table

    # Freeze and rescan until all observed members are stopped. No parent is
    # terminated while its children are still being discovered.
    deadline = time.monotonic() + 3
    while True:
        table = refresh()
        active = [pid for pid in owned if "T" not in table[pid][2]]
        if (not active and not unverified) or time.monotonic() >= deadline:
            break
        for pid in active:
            send(owned[pid], signal.SIGSTOP)
        time.sleep(.02)

    for sig in (signal.SIGTERM, signal.SIGKILL):
        deadline = time.monotonic() + grace
        sent.clear()
        while True:
            refresh()
            if not owned and not unverified:
                # Collect a child reparented while the last owner exited.
                refresh()
                if not owned and not unverified:
                    process.wait(timeout=grace)
                    return
            for pid in owned.keys() - sent:
                receipt["signal"] = sig.name
                send(owned[pid], sig)
                if sig == signal.SIGTERM and pid not in initially_stopped:
                    send(owned[pid], signal.SIGCONT)
                sent.add(pid)
            if time.monotonic() >= deadline:
                if sig == signal.SIGTERM:
                    print("==> Swift E2E processes still running after SIGTERM; sending SIGKILL", flush=True)
                break
            time.sleep(.05)
    raise RuntimeError(f"owned processes still present after SIGKILL: {sorted(owned.keys() | unverified)}")


def main():
    timeout = int(sys.argv[1])
    path = sys.argv[2]
    env = os.environ.copy()
    marker = secrets.token_hex(24)
    previous_orphans = prepare() if timeout else {}
    if timeout and sys.platform == "darwin":
        env["WENDY_E2E_TIMEOUT_OWNER"] = marker
    started = time.monotonic()
    # Preserve the original heredoc runner's empty stdin.
    process = subprocess.Popen(sys.argv[3:], start_new_session=True, env=env, stdin=subprocess.DEVNULL)
    try:
        return process.wait(timeout=timeout or None)
    except subprocess.TimeoutExpired:
        elapsed = time.monotonic() - started
    message = (f"Swift E2E test process exceeded {timeout} seconds and was "
               "terminated before the GitHub Actions job timeout.")
    print(f"::error::{message}\n==> {message}", flush=True)
    receipt = dict(kind="wendy-e2e-timeout", phase="swift test", timeoutSeconds=timeout,
                   elapsedSeconds=round(elapsed, 3), exitStatus=124, message=message, signal="SIGTERM")
    try:
        drain(process, f"WENDY_E2E_TIMEOUT_OWNER={marker}".encode(), previous_orphans, receipt)
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        receipt["cleanupError"] = str(error)
        print(f"==> WARNING: timeout cleanup failed: {error}", file=sys.stderr, flush=True)
    receipt["terminatedAt"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    Path(path).parent.mkdir(parents=True, exist_ok=True)
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(receipt, handle, indent=2, sort_keys=True)
        handle.write("\n")
    return 124


if __name__ == "__main__":
    sys.exit(main())
