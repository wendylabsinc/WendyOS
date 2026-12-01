"""Offline controls for the dashboard observer; no Agent or product app is run."""
import contextlib
import errno
import json
from io import StringIO
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch
import uuid

try:
    import pyte
except ImportError:
    raise unittest.SkipTest("dashboard terminal controls require pyte")
sys.path.insert(0, str(Path(__file__).resolve().parent))
import runtime_dashboard as observer
from dashboard_terminal import terminal
from runtime_dashboard import App, exclude_peer, metrics, operate, row_states


def app():
    return App(f"e2e-{uuid.uuid4()}", "12345", str(uuid.uuid4()))


class ScreenTests(unittest.TestCase):
    def test_metrics_require_complete_numeric_rows_and_units(self):
        rows = ["12:30:01 container.cpu.usage │", "0.012 s │",
                "12:30:01 container.memory.usage │", "4096 By │"]
        self.assertEqual(len(metrics(rows)), 2)
        for incomplete in (["METRICS │", "Waiting for metrics... │"], rows[:2], rows[2:]):
            self.assertFalse(metrics(incomplete))
        for i, text in [(1, "inf s"), (1, "-1 s"), (1, "3 By"), (3, "0 By"), (3, "4 s")]:
            with self.subTest(text=text):
                self.assertFalse(metrics(rows[:i] + [text + " │"] + rows[i+1:]))

    def test_peer_may_appear_in_inventory_only(self):
        peer = app()
        exclude_peer([peer.name + " RUNNING │ selected log"], peer)
        for token in (peer.name, peer.instance):
            with self.assertRaisesRegex(ValueError, "peer log"):
                exclude_peer(["owned │ INFO " + token], peer)

    def test_rows_require_two_distinct_unambiguous_ids_and_one_cursor(self):
        a, b = app().name, app().name
        summary = "  2 apps  ● 1 running  ○ 1 stopped"
        rows = ["> ●  " + a[:29] + "… 1.0", "  ○  " + b[:29] + "… 1.0"]
        self.assertEqual(row_states(rows + [summary], a, b), [(a, True, "●"), (b, False, "○")])
        for bad in (rows, [rows[0], summary], [rows[0], rows[0], summary],
                    [rows[0], "> " + rows[1], summary], rows + [summary.replace("2 apps", "3 apps")],
                    rows + [summary.replace("1 running", "2 running")],
                    rows + ["  ● wendy-ros2-system-cli  1.0", summary]):
            self.assertFalse(row_states(bad, a, b))
        self.assertFalse(row_states(rows + [summary], a, a[:30] + "1234"))

    def test_wrong_full_confirmation_cannot_reach_action(self):
        a, b = app(), app()
        prefix = ["> ● " + a.name[:29] + "… 1.0", "  ● " + b.name[:29] + "… 1.0",
                  "2 apps  ● 2 running  ○ 0 stopped"]
        class Frames:
            def __init__(self):
                self.keys = []
            def send(self, key):
                self.keys.append(key)
            def until(self, description, predicate):
                lines = prefix + ([f"Remove {b.name}? [y/N]"] if self.keys else [])
                if not predicate(lines):
                    raise TimeoutError(description)
                return predicate(lines)
        frames = Frames()
        with self.assertRaisesRegex(TimeoutError, "full selected ID"):
            operate(frames, a, b, "●", b"x")
        self.assertEqual(frames.keys, [b"r"])


class TaskTests(unittest.TestCase):
    def test_only_the_system_inspector_can_accompany_the_apps(self):
        helper = observer.ROS_HELPER
        version = observer.ROS_INSPECTOR_VERSION
        apps = {"target": 10, "peer_web": 20}
        info = {"ID": helper, "SnapshotKey": helper, "Snapshotter": "overlayfs", "CreatedAt": "creation",
                "Image": "ghcr.io/wendylabsinc/wendy-ros2-inspector@" + version,
                "Spec": {"process": {"args": ["sleep", "infinity"]}},
                "Labels": {"sh.wendy/ros2.system-cli": "humble", "sh.wendy/ros2.rmw": "rmw_fastrtps_cpp",
                           "sh.wendy/ros2.inspector.version": version}}

        def observe(tasks, data):
            with patch.object(observer, "task_pids", return_value=tasks), patch.object(
                    observer, "ctr", return_value=json.dumps(data, indent=2).splitlines()) as ctr:
                result = observer.dashboard_tasks(apps.keys())
                if helper in tasks:
                    ctr.assert_called_once_with("containers", "info", helper)
                else:
                    ctr.assert_not_called()
                return result

        owned = {**apps, helper: 30}
        self.assertEqual(observe(apps, None), (apps, None))
        self.assertEqual(observe(owned, info), (owned, "creation"))
        for tasks in ({**apps, "foreign": 30}, {**owned, "foreign": 40}, {**apps, helper: 20}, {helper: 30}):
            with self.subTest(tasks=tasks), self.assertRaisesRegex(ValueError, "inventory"):
                observe(tasks, info)
        for key, value in (("ID", "other"), ("Image", "unqualified"), ("SnapshotKey", "other"),
                           ("Snapshotter", "other"), ("CreatedAt", ""), ("Spec", {"process": {"args": []}}),
                           ("Labels", {**info["Labels"], "sh.wendy/app.id": "other"}),
                           ("Labels", {**info["Labels"], "sh.wendy/ros2.rmw": "other"}),
                           ("Labels", {**info["Labels"], "sh.wendy/ros2.inspector.version": "other"}),
                           ("Labels", {**info["Labels"], "sh.wendy/ros2.system-cli": "other"})):
            with self.subTest(key=key, value=value), self.assertRaisesRegex(ValueError, "identity"):
                observe(owned, {**info, key: value})

    def test_quit_stop_and_start_preserve_helper_and_peer(self):
        target, peer = app(), app()
        peer.port += 1
        helper = observer.ROS_HELPER
        peer_task = peer.name + "_web"
        initial = {target.name: 10, peer_task: 20, helper: 30}
        stopped = {peer_task: 20, helper: 30}
        baseline = [(initial, "creation"), (initial, "creation"), (stopped, "creation"),
                    ({**stopped, target.name: 40}, "creation")]
        restarted = dict(app=target.name, version="1.0.0", requests=1, instance=str(uuid.uuid4()))

        def run(snapshots):
            with contextlib.ExitStack() as stack:
                for name in ("dashboard_terminal.terminal", "runtime_dashboard.dashboard",
                             "runtime_dashboard.operate"):
                    stack.enter_context(patch(name))
                sock = stack.enter_context(patch("runtime_dashboard.socket.socket"))
                sock.return_value.__enter__.return_value.connect_ex.return_value = errno.ECONNREFUSED
                stack.enter_context(patch.object(observer, "request", side_effect=lambda a: {"instance": a.instance}))
                stack.enter_context(patch.object(observer, "read_service", return_value=restarted))
                stack.enter_context(patch.object(observer, "dashboard_tasks", side_effect=snapshots))
                observer.main(target, peer, Path("."))

        run(baseline)
        for i, phase in ((1, "quit"), (2, "stop"), (3, "start")):
            for changed in (helper, peer_task, "creation"):
                snapshots = baseline.copy()
                tasks, created = snapshots[i]
                if changed == "creation":
                    snapshots[i] = tasks, "new creation"
                else:
                    snapshots[i] = {**tasks, changed: 99}, created
                with self.subTest(phase=phase, changed=changed), self.assertRaisesRegex(ValueError, phase):
                    run(snapshots)


CHILD = r"""
import os, signal, sys, termios, tty
attrs = termios.tcgetattr(0)
tty.setraw(0)
def paint():
    columns, rows = os.get_terminal_size(0)
    os.write(1, f'\x1b[2J\x1b[Hlive {columns}x{rows}'.encode())
signal.signal(signal.SIGWINCH, lambda *_: paint())
paint()
key = os.read(0, 1)
if key == b'u':
    os.write(1, b'\x1b[Hoverwritten\x1b[K')
    key = os.read(0, 1)
assert key == b'q'
if sys.argv[1] != 'raw':
    termios.tcsetattr(0, termios.TCSANOW, attrs)
sys.exit(3 if sys.argv[1] == 'bad-exit' else 0)
"""


class PTYTests(unittest.TestCase):
    def case(self, path, mode):
        return terminal([sys.executable, "-c", CHILD, mode], os.environ.copy(), Path(path) / "dashboard.pty")

    def test_live_resize_erasure_and_keyboard_quit(self):
        with tempfile.TemporaryDirectory() as path, self.case(path, "clean") as t:
            t.until("startup", lambda rows: rows[0].strip() == "live 360x22")
            t.resize(313, 29)
            t.until("application observed SIGWINCH", lambda rows: rows[0].strip() == "live 313x29")
            t.send(b"u")
            t.until("replacement", lambda rows: rows[0].strip() == "overwritten")
            self.assertFalse(any("live 313x29" in line for line in t.screen.display))

    def test_completed_before_first_poll_validates_and_records_exit_bytes(self):
        startup = b'\x1b[2J\x1b[Hready'
        for label, final, error in (
            ("dashboard", b'\r\napp=forbidden-peer\x1b[2J\x1b[Hclean', "peer log token"),
            ("app-list", b'\x1b[2J\x1b[HError: late failure', "late diagnostic"),
            ("clean", b'\x1b[2J\x1b[Hclosed', None),
        ):
            with self.subTest(label=label), tempfile.TemporaryDirectory() as root:
                transcript = Path(root) / f"{label}.pty"
                log = StringIO()
                child = f"""
import os,tty,termios
old = termios.tcgetattr(0)
tty.setraw(0)
os.write(1,{startup!r})
assert os.read(0,1) == b'q'
os.write(1,{final!r})
termios.tcsetattr(0,termios.TCSANOW,old)
"""
                verdict = self.assertRaisesRegex(ValueError, error) if error else contextlib.nullcontext()
                with contextlib.ExitStack() as patches, contextlib.redirect_stdout(log), contextlib.redirect_stderr(StringIO()), verdict:
                    with tempfile.TemporaryDirectory() as private:
                        with terminal([sys.executable, "-c", child], dict(os.environ, TMPDIR=private), transcript) as t:
                            def check(lines):
                                if any("Error: late failure" in line for line in lines):
                                    raise ValueError("late diagnostic")
                            t.check = check
                            t.forbidden = (b"app=forbidden-peer",)
                            t.until("ready", lambda rows: rows[0].strip() == "ready")
                            send = t.send
                            def exit_before_poll(keys):
                                send(keys)
                                t.proc.wait(timeout=2)
                                # Split the real kernel tail across reads, including
                                # the forbidden token; leave every observed byte intact.
                                read = os.read
                                patches.enter_context(patch.object(os, "read", lambda fd, n: read(fd, min(n, 8))))
                            t.send = exit_before_poll
                self.assertFalse(Path(private).exists())
                self.assertEqual(transcript.read_bytes(), startup + final)
                self.assertEqual(t.proc.returncode, 0)
                with self.assertRaises(ProcessLookupError):
                    os.killpg(t.proc.pid, 0)
                self.assertIn(f"{transcript.name} byte {len(startup)}: observed ready", log.getvalue())
                self.assertIn(f"{transcript.name} byte {len(startup)}: send b'q'", log.getvalue())
                self.assertIn(f"PTY transcript {transcript.name}: {len(startup + final)} bytes", log.getvalue())

    def test_erased_peer_log_still_fails(self):
        with tempfile.TemporaryDirectory() as path, contextlib.redirect_stderr(StringIO()):
            child = "import os;os.write(1,b'app=peer\\x1b[2J\\x1b[Hclean');input()"
            with self.assertRaisesRegex(ValueError, "peer log token"):
                with terminal([sys.executable, "-c", child], os.environ.copy(), Path(path) / "dashboard.pty") as t:
                    t.forbidden = (b"app=peer",)
                    t.until("clean visible screen", lambda rows: "clean" in rows[0])

    def test_nonzero_exit_and_raw_mode_fail_even_after_q(self):
        for mode in ("bad-exit", "raw"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as path:
                with contextlib.redirect_stderr(StringIO()), self.assertRaises(RuntimeError):
                    with self.case(path, mode) as t:
                        t.until("startup", lambda rows: "live 360x22" in rows[0])
                with self.assertRaises(ProcessLookupError):
                    os.killpg(t.proc.pid, 0)

    def test_unreached_render_fails_and_reaps_the_child(self):
        with tempfile.TemporaryDirectory() as path, contextlib.redirect_stderr(StringIO()):
            with self.assertRaises(TimeoutError):
                with self.case(path, "clean") as t:
                    t.until("missing", lambda rows: "missing" in rows[0], seconds=0.3)
            with self.assertRaises(ProcessLookupError):
                os.killpg(t.proc.pid, 0)


if __name__ == "__main__":
    unittest.main()
