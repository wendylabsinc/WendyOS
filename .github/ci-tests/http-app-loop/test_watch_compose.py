"""Offline watcher-driver controls using real child processes and loopback HTTP."""
import json
import os
import runpy
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest

HERE = Path(__file__).resolve().parent
FAILURE = "✗ deploy failed: "
CANCEL = FAILURE + "context canceled (still watching)"


def wait_for(predicate):
    deadline = time.monotonic() + 8
    while not predicate():
        if time.monotonic() >= deadline:
            raise TimeoutError("control did not reach its expected boundary")
        time.sleep(0.01)


def control_watcher(work, mode):
    if os.getsid(0) != os.getpid() or os.getpgrp() != os.getpid():
        raise RuntimeError("control watcher must lead a dedicated session and group")
    (work / "group").write_text(str(os.getpid()))

    def interrupt(*_):
        if mode != "no-ack":
            print("Stopping watch.", flush=True)
        if mode in ("cancel", "no-ack", "error-after"):
            wait_for(lambda: "Sent SIGINT" in (work / "driver.log").read_text())
        if mode in ("cancel", "no-ack"):
            print(CANCEL, flush=True)
        if mode == "error-after":
            print(FAILURE + "image unavailable (still watching)", flush=True)
        sys.exit(0)

    signal.signal(signal.SIGINT, interrupt)
    if mode in ("orphan", "fails-then-exits", "outer-term", "normal-with-child"):
        # Simulate a helper which survives the leader and ignores two signals.
        subprocess.Popen([sys.executable, "-c",
                          "import os,signal,sys,time; from pathlib import Path; "
                          "signal.signal(signal.SIGINT,signal.SIG_IGN); "
                          "signal.signal(signal.SIGTERM,signal.SIG_IGN); "
                          "Path(sys.argv[1]).write_text(str(os.getpid())); time.sleep(60)",
                          str(work / "descendant")])
        wait_for((work / "descendant").exists)
        if mode in ("orphan", "fails-then-exits"):
            print(FAILURE + "controlled failure", flush=True)
            if mode == "orphan":
                return
    if mode not in ("orphan", "fails-then-exits", "outer-term"):
        for cycle in (1, 2):
            print("↻ change detected — redeploying...", flush=True)
            (work / f"cycle{cycle}").touch()
            wait_for((work / f"go{cycle}").exists)
            print("✓ redeployed in 100ms", flush=True)
        wait_for((work / "snapshot2").exists)
        if mode == "late":
            print(FAILURE + "later unexpected cycle (still watching)", flush=True)
        if mode == "early-cancel":
            print(CANCEL, flush=True)
        if mode == "extra":
            print("↻ change detected — redeploying...\n✓ redeployed in 1ms", flush=True)
        (work / "printed").touch()
    while True:
        signal.pause()


@unittest.skipUnless(os.name == "posix", "watch supervision requires POSIX process groups")
class WatchDriverTests(unittest.TestCase):
    def control(self, mode):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            project = work / "e2e-watch-control"
            project.mkdir()
            compose = project / "compose.yml"
            compose.write_text('{"services":{"web":{}}}')
            # Pause the updated snapshot until the late diagnostic, when present,
            # has actually reached the watch transcript.
            ctr = work / "ctr"
            ctr.write_text('''#!/bin/sh
set -eu
cd "$CONTROL_WORK"
if test -e snapshot1; then
    touch snapshot2
    while ! test -e printed; do sleep .01; done
else
    touch snapshot1
fi
cat tasks
''')
            ctr.chmod(0o700)
            with socket.socket() as free, socket.socket() as second:
                free.bind(("127.0.0.1", 0))
                second.bind(("127.0.0.1", 0))
                port = free.getsockname()[1]
                sibling = second.getsockname()[1]
            with (work / "driver.log").open("w") as log:
                proc = subprocess.Popen(
                    [sys.executable, "-I", str(HERE / "watch_compose.py"), str(project), str(port), str(sibling),
                     sys.executable, "-I", __file__, "watcher", str(work), mode],
                    stdout=subprocess.PIPE, stderr=log, text=True,
                    env=dict(os.environ, CONTROL_WORK=str(work), PATH=str(work)+":"+os.environ["PATH"]),
                )
            servers = {}
            group_gone = False

            def start(name):
                env = json.loads(compose.read_text())["services"][name]["environment"]
                servers[name] = subprocess.Popen([sys.executable, str(HERE / "main.py")],
                    env=dict(os.environ, WENDY_APP_ID=project.name, **env),
                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

            def release_cycle(n):
                (work / "tasks").write_text("TASK PID STATUS\n" + "".join(
                    f"{project.name}_{name} {server.pid} RUNNING\n" for name, server in servers.items()))
                (work / f"go{n}").touch()

            try:
                if mode in ("orphan", "fails-then-exits", "outer-term"):
                    wait_for((work / "descendant").exists)
                    if mode == "outer-term":
                        proc.terminate()
                else:
                    wait_for((work / "cycle1").exists)
                    start("web")
                    start("sibling")
                    release_cycle(1)
                    wait_for(lambda: '"2.0.0"' in compose.read_text())
                    servers["web"].terminate()
                    servers["web"].wait(timeout=3)
                    start("web")
                    release_cycle(2)
                stdout, _ = proc.communicate(timeout=15)
                stderr = (work / "driver.log").read_text()
                if mode in ("normal", "cancel", "normal-with-child"):
                    self.assertEqual(proc.returncode, 0, stderr)
                    observed = json.loads(stdout)
                    self.assertEqual(observed["afterInterrupt"]["web"]["pid"], servers["web"].pid)
                    if mode == "cancel":
                        self.assertIn("Stopping watch.\n" + CANCEL, stderr)
                else:
                    self.assertNotEqual(proc.returncode, 0, stderr)
                    self.assertFalse(stdout, stdout)
                    if mode == "extra":
                        self.assertIn("expected the initial deploy and one edit", stderr)
                    elif mode == "outer-term":
                        self.assertEqual(proc.returncode, 128 + signal.SIGTERM)
                    elif mode != "orphan":
                        self.assertIn("watch reported a failed deploy", stderr)
                if (work / "descendant").exists():
                    self.assertIn("SIGKILL", stderr)
                    with self.assertRaises(ProcessLookupError):
                        os.kill(int((work / "descendant").read_text()), 0)
                with self.assertRaises(ProcessLookupError):
                    os.killpg(int((work / "group").read_text()), 0)
                group_gone = True
                return dict(driverExit=proc.returncode, stdout=stdout, stderr=stderr,
                            reapedGroup=int((work / "group").read_text()))
            finally:
                if proc.poll() is None:
                    proc.terminate()
                    proc.wait(timeout=12)
                # Keep a failing regression control from leaking its owned helpers.
                if not group_gone and (work / "group").exists():
                    try:
                        os.killpg(int((work / "group").read_text()), signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                for server in servers.values():
                    server.terminate()
                    server.wait(timeout=3)

    def test_failure_overlapping_signal_delivery_is_ambiguous(self):
        validate = runpy.run_path(str(HERE / "watch_compose.py"))["validate_cycles"]
        cycles = ("↻ change detected — redeploying...\n✓ redeployed in 100ms\n" * 2).encode()
        stopping = b"Stopping watch.\n"
        log = cycles + stopping + CANCEL.encode() + b"\n"
        with self.assertRaisesRegex(RuntimeError, "watch reported a failed deploy"):
            validate(log, len(cycles), len(cycles + stopping) + 1)

    def test_failure_after_updated_snapshot_begins(self):
        self.control("late")

    def test_cancellation_diagnostic_before_interrupt(self):
        self.control("early-cancel")

    def test_unexpected_third_cycle(self):
        self.control("extra")

    def test_unrelated_failure_after_interrupt(self):
        self.control("error-after")

    def test_cancellation_without_watcher_acknowledgement(self):
        self.control("no-ack")

    def test_clean_interrupt(self):
        self.control("normal")

    def test_acknowledged_intentional_cancellation(self):
        self.control("cancel")

    def test_descendant_drained_after_successful_leader_exit(self):
        self.control("normal-with-child")

    def test_cleanup_after_leader_has_already_exited(self):
        self.control("orphan")

    def test_cleanup_after_failed_leader_accepts_interrupt(self):
        self.control("fails-then-exits")

    def test_outer_termination_reaps_watch_group(self):
        self.control("outer-term")


if __name__ == "__main__":
    if sys.argv[1:2] == ["watcher"]:
        control_watcher(Path(sys.argv[2]), sys.argv[3])
    else:
        unittest.main()
