"""Process/terminal failure controls; these children do not simulate the CLI."""
import json
import os
import pathlib
import select
import signal
import subprocess
import sys
import tempfile
import time
import unittest

from pty_driver import Terminal, group_exists


class TerminalControls(unittest.TestCase):
    def terminal(self, directory, source, timeout=2):
        return Terminal([sys.executable, "-u", "-c", source], directory,
                        pathlib.Path(directory) / "receipt.json", timeout=timeout)

    def assert_reaped(self, terminal):
        receipt = json.loads(terminal.receipt.read_text())
        self.assertTrue(receipt["reaped"])
        self.assertTrue(receipt["groupGone"])
        self.assertFalse(group_exists(terminal.pid))
        with self.assertRaises(ProcessLookupError):
            os.kill(terminal.pid, 0)
        return receipt

    def test_nonzero_exit_is_not_a_timeout(self):
        with tempfile.TemporaryDirectory() as directory:
            terminal = self.terminal(directory, "print('started'); raise SystemExit(7)")
            try:
                terminal.expect("started")
                terminal.finish()
            finally:
                terminal.close()
            receipt = self.assert_reaped(terminal)
            self.assertEqual(receipt["exit"], 7)
            self.assertFalse(receipt["timedOut"])

    def test_missing_prompt_after_exit_zero_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            terminal = self.terminal(directory, "pass")
            try:
                with self.assertRaisesRegex(RuntimeError, "exited 0 before prompt"):
                    terminal.expect("missing")
            finally:
                terminal.close()
            self.assertFalse(self.assert_reaped(terminal)["timedOut"])

    def test_prompt_deadline_terminates_and_reaps(self):
        with tempfile.TemporaryDirectory() as directory:
            terminal = self.terminal(directory, "import time; print('started'); time.sleep(120)")
            try:
                terminal.expect("started")
                with self.assertRaises(TimeoutError):
                    terminal.expect("missing", seconds=0.1)
            finally:
                terminal.close()
            receipt = self.assert_reaped(terminal)
            self.assertTrue(receipt["timedOut"])
            self.assertEqual(receipt["exit"], -signal.SIGTERM)

    def test_driver_cancellation_reaps_its_child(self):
        with tempfile.TemporaryDirectory() as directory:
            receipt = pathlib.Path(directory) / "receipt.json"
            plan = pathlib.Path(directory) / "plan.json"
            plan.write_text(json.dumps({
                "argv": [sys.executable, "-u", "-c", "import time; print('started'); time.sleep(120)"],
                "cwd": directory, "receipt": str(receipt),
                "steps": [{"expect": "missing"}],
            }))
            driver = subprocess.Popen([sys.executable, str(pathlib.Path(__file__).with_name("pty_driver.py")),
                                       "drive", str(plan)], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                self.assertTrue(select.select([driver.stdout], [], [], 3)[0], "child never started")
                self.assertIn(b"started", driver.stdout.readline())
                driver.terminate()
                _, error = driver.communicate(timeout=5)
                self.assertNotEqual(driver.returncode, 0)
                self.assertIn(b"PTY driver received signal", error)
                data = json.loads(receipt.read_text())
                self.assertTrue(data["reaped"])
                self.assertTrue(data["groupGone"])
                self.assertFalse(data["timedOut"])
                with self.assertRaises(ProcessLookupError):
                    os.kill(data["pid"], 0)
            finally:
                if driver.poll() is None:
                    driver.kill()
                driver.wait(timeout=3)
                driver.stdout.close()
                driver.stderr.close()

    def test_success_requires_exit_and_files_without_a_final_banner(self):
        with tempfile.TemporaryDirectory() as directory:
            source = "import pathlib; pathlib.Path('created').write_text('complete')"
            terminal = self.terminal(directory, source)
            try:
                time.sleep(0.1)
                terminal.finish()
                self.assertEqual(terminal.exit, 0)
                self.assertEqual((pathlib.Path(directory) / "created").read_text(), "complete")
            finally:
                terminal.close()
            self.assert_reaped(terminal)

    def test_terminal_queries_receive_immediate_replies(self):
        with tempfile.TemporaryDirectory() as directory:
            source = r"""import os, tty, time
tty.setraw(0)
os.write(1, b'\x1b]11;')
time.sleep(0.01)
os.write(1, b'?\x07\x1b[6n')
expected = b'\x1b]11;rgb:0000/0000/0000\x07\x1b[1;1R'
received = b''
while len(received) < len(expected): received += os.read(0, 100)
assert received == expected, repr(received)
print('queries answered', flush=True)
"""
            terminal = self.terminal(directory, source)
            try:
                terminal.expect("queries answered", seconds=2)
                terminal.finish()
            finally:
                terminal.close()
            self.assertEqual(self.assert_reaped(terminal)["exit"], 0)

    def test_descendants_are_removed_after_success_and_cancellation(self):
        for event in ("success", "cancel"):
            with self.subTest(event=event), tempfile.TemporaryDirectory() as directory:
                source = """import os, pathlib, signal, sys, time
pid = os.fork()
if pid == 0:
    signal.signal(signal.SIGHUP, signal.SIG_IGN)
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    pathlib.Path('descendant').write_text(str(os.getpid()))
    time.sleep(120)
    os._exit(0)
while not pathlib.Path('descendant').exists(): time.sleep(0.005)
print('ready', flush=True)
if sys.argv[1] == 'cancel': time.sleep(120)
"""
                terminal = Terminal([sys.executable, "-u", "-c", source, event], directory,
                                    pathlib.Path(directory) / "receipt.json")
                descendant = None
                try:
                    terminal.expect("ready")
                    descendant = int((pathlib.Path(directory) / "descendant").read_text())
                    if event == "success":
                        terminal.finish()
                    terminal.close()
                    receipt = self.assert_reaped(terminal)
                    with self.assertRaises(ProcessLookupError):
                        os.kill(descendant, 0)
                    print(json.dumps({"control": event, "descendantGone": descendant, "receipt": receipt}))
                finally:
                    # Keep a broken control from leaving its deliberately stubborn child.
                    if descendant is not None:
                        try:
                            os.kill(descendant, signal.SIGKILL)
                        except ProcessLookupError:
                            pass

    def test_config_backup_is_private_and_never_printed(self):
        with tempfile.TemporaryDirectory() as directory:
            home = pathlib.Path(directory)
            work = home / "work"
            work.mkdir()
            config = home / ".wendy/config.json"
            config.parent.mkdir()
            original = b'{"private_test_value":"synthetic-private-config"}\n'
            config.write_bytes(original)
            config.chmod(0o640)
            driver = pathlib.Path(__file__).with_name("pty_driver.py").resolve()
            env = {**os.environ, "HOME": str(home)}
            def call(*args):
                return subprocess.run([sys.executable, "-I", str(driver), *args],
                                      cwd=work, env=env, capture_output=True, check=True, timeout=5)
            try:
                result = call("prepare", "init")
                state = (work / "authoring-state.json").read_bytes()
                self.assertNotIn(b"synthetic-private-config", result.stdout + state)
                backup = pathlib.Path(json.loads(state)["root"]) / "config.backup"
                self.assertEqual(backup.stat().st_mode & 0o777, 0o600)
                self.assertEqual(backup.read_bytes(), original)
            finally:
                result = call("cleanup")
                self.assertNotIn(b"synthetic-private-config", result.stdout)
            self.assertEqual(config.read_bytes(), original)
            self.assertEqual(config.stat().st_mode & 0o777, 0o640)
            self.assertFalse((work / "authoring-state.json").exists())

    def test_shared_or_linked_config_is_rejected_before_fixture_writes(self):
        driver = pathlib.Path(__file__).with_name("pty_driver.py").resolve()
        for kind in ("init", "services"):
            for arrangement in ("directory-link", "file-link", "hard-link", "shared-directory", "shared-file"):
                with self.subTest(kind=kind, arrangement=arrangement), tempfile.TemporaryDirectory() as directory:
                    base = pathlib.Path(directory)
                    home = base / "home"
                    work = home / "work"
                    work.mkdir(parents=True)
                    other = base / "other"
                    other.mkdir()
                    original = b'{"private_test_value":"separate-owner"}\n'
                    external = other / "config.json"
                    external.write_bytes(original)
                    external.chmod(0o640)
                    config_directory = home / ".wendy"
                    if arrangement == "directory-link":
                        config_directory.symlink_to(other, target_is_directory=True)
                    else:
                        config_directory.mkdir()
                        config = config_directory / "config.json"
                        if arrangement == "file-link":
                            config.symlink_to(external)
                        elif arrangement == "hard-link":
                            os.link(external, config)
                        else:
                            config.write_bytes(original)
                            config.chmod(0o640)
                            if arrangement == "shared-directory":
                                config_directory.chmod(0o770)
                            else:
                                config.chmod(0o660)
                    def snapshot():
                        return {p.relative_to(base).as_posix(): (
                            p.lstat().st_mode, p.lstat().st_uid, p.lstat().st_nlink,
                            os.readlink(p) if p.is_symlink() else p.read_bytes() if p.is_file() else None
                        ) for p in base.rglob("*")}
                    before = snapshot()
                    result = subprocess.run([sys.executable, "-I", str(driver), "prepare", kind],
                                            cwd=work, env={**os.environ, "HOME": str(home)},
                                            capture_output=True, timeout=5)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(b"requires owned, unlinked config paths", result.stderr)
                    self.assertEqual(snapshot(), before)
                    self.assertEqual(list(work.iterdir()), [])

    def test_manifest_links_are_rejected_without_recording_private_bytes(self):
        driver = pathlib.Path(__file__).with_name("pty_driver.py").resolve()
        for arrangement in ("symlink", "hardlink"):
            with self.subTest(arrangement=arrangement), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                project = root / "project"
                project.mkdir()
                secret = b'{"private_test_value":"synthetic-observer-private-value"}\n'
                backup = root / "config.backup"
                backup.write_bytes(secret)
                backup.chmod(0o600)
                manifest = project / "wendy.json"
                if arrangement == "symlink":
                    manifest.symlink_to(backup)
                else:
                    os.link(backup, manifest)
                result = subprocess.run([sys.executable, "-I", str(driver), "observe", str(project)],
                                        capture_output=True, timeout=5)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, b"")
                self.assertNotIn(b"synthetic-observer-private-value", result.stdout + result.stderr)
                self.assertEqual(backup.read_bytes(), secret)

    def test_new_config_modes_and_cleanup_under_shared_umask(self):
        driver = pathlib.Path(__file__).with_name("pty_driver.py").resolve()
        for mask in (0o022, 0o002):
            for kind in ("init", "services"):
                with self.subTest(mask=oct(mask), kind=kind), tempfile.TemporaryDirectory() as directory:
                    home = pathlib.Path(directory)
                    work = home / "work"
                    work.mkdir()
                    env = {**os.environ, "HOME": str(home)}
                    def call(*args):
                        return subprocess.run([sys.executable, "-I", str(driver), *args],
                                              cwd=work, env=env, umask=mask,
                                              capture_output=True, check=True, timeout=5)
                    try:
                        call("prepare", kind)
                        config = home / ".wendy/config.json"
                        self.assertEqual(config.parent.stat().st_mode & 0o7777, 0o700)
                        self.assertEqual(config.stat().st_mode & 0o7777, 0o600)
                    finally:
                        call("cleanup")
                    self.assertFalse(config.exists())
                    self.assertEqual(list(work.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
