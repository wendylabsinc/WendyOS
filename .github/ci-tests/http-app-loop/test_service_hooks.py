"""Offline controls of the hook journal, real hook process and interrupt oracle."""
import copy
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from service_hooks import check_release, collect, configure, events, interrupt, match_http, release_program
from owned_process import owned_process


def entry(label, app="e2e-control"):
    return dict(label=label, app=app, service="" if label == "group" else label, pid=100,
                at=150 if label == "slow" else 50, phase="entry")


class HookControls(unittest.TestCase):
    def test_exactly_one_outcome_per_correct_scope(self):
        labels = {"fast", "group", "slow"}
        rows = []
        for label in sorted(labels):
            row = entry(label)
            rows.extend((row, dict(row, phase="observed")))
        self.assertEqual(collect(rows, "e2e-control", labels).keys(), labels)
        for bad in [
            rows + [entry("fast")], rows + [entry("group")], rows + [entry("slow")],
            [entry("slow")], [dict(entry("group"), service="slow")],
            [dict(entry("fast"), app="other")], [dict(entry("group"), phase="observed")],
            [entry("fast"), dict(entry("fast"), phase="error")],
            [entry("fast"), dict(entry("fast"), pid=201, phase="observed")],
        ]:
            allowed = {"fast", "group"} if len(bad) == 1 else labels
            with self.subTest(bad=bad[-1]), self.assertRaises(ValueError):
                collect(bad, "e2e-control", allowed)
        self.assertNotEqual(collect(rows[:-2], "e2e-control", labels).keys(), labels)

    def test_witnesses_on_each_side_of_release(self):
        ready = {name: entry(name) for name in ("fast", "group", "slow")}
        check_release(ready, {"released": 100})
        for label, at in [("slow", 99), ("group", 100), ("fast", 101)]:
            bad = copy.deepcopy(ready)
            bad[label]["at"] = at
            with self.subTest(label=label), self.assertRaises(ValueError):
                check_release(bad, {"released": 100})

    def test_exec_release_requires_exact_service_and_a_new_sentinel(self):
        with tempfile.TemporaryDirectory() as tmp:
            started, gate = [Path(tmp) / name for name in ("started", "gate")]
            started.write_text(str(time.monotonic_ns()))
            cmd = [sys.executable, "-c", release_program("owned", str(started), str(gate))]
            for app, role in [("wrong", "slow"), ("owned", "fast")]:
                result = subprocess.run(cmd, capture_output=True, timeout=3,
                                        env=dict(os.environ, WENDY_APP_ID=app, E2E_HTTP_VERSION=role))
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(gate.exists())
            env = dict(os.environ, WENDY_APP_ID="owned", E2E_HTTP_VERSION="slow")
            receipt = json.loads(subprocess.check_output(cmd, env=env, timeout=3))
            self.assertTrue(gate.is_file())
            self.assertEqual((receipt["app"], receipt["service"]), ("owned", "slow"))
            self.assertLess(receipt["started"], receipt["released"])
            self.assertNotEqual(subprocess.run(cmd, env=env, capture_output=True, timeout=3).returncode, 0)

    def test_generated_service_hook_observes_its_first_real_http_response(self):
        with tempfile.TemporaryDirectory() as tmp:
            project = Path(tmp) / "e2e-control"
            project.mkdir()
            shutil.copyfile(HERE / "main.py", project / "main.py")
            journal = project / "journal"
            journal.touch()
            with socket.socket() as one, socket.socket() as two:
                one.bind(("127.0.0.1", 0))
                two.bind(("127.0.0.1", 0))
                ports = {"fast": one.getsockname()[1], "slow": two.getsockname()[1]}
            configure(project, ports, "control-image", journal)
            config = json.loads((project / "wendy.json").read_text())
            self.assertEqual(config["services"]["fast"]["dependsOn"], ["slow"])
            for label in ports:
                self.assertEqual(config["services"][label]["readiness"]["tcpSocket"]["port"], ports[label])

            def command(label):
                template = config["services"][label]["hooks"]["postStart"]["cli"]
                return template.replace("${WENDY_APP_ID}", project.name).replace("${WENDY_SERVICE_NAME}", label)

            # An early slow hook records its entry AND the refused connection.
            early = subprocess.run(["sh", "-c", command("slow")], capture_output=True, timeout=5)
            self.assertNotEqual(early.returncode, 0)
            self.assertEqual([r["phase"] for r in events(journal)], ["entry", "error"])
            journal.write_text("")
            server = subprocess.Popen([sys.executable, "-u", "entry.py"], cwd=project/"fast",
                                      env=dict(os.environ, WENDY_APP_ID=project.name,
                                               **config["services"]["fast"]["env"]),
                                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                for _ in range(100):
                    with socket.socket() as check:
                        if check.connect_ex(("127.0.0.1", ports["fast"])) == 0:
                            break
                    time.sleep(0.03)
                with owned_process(["sh", "-c", command("fast")], project/"hook.log") as hook:
                    deadline = time.monotonic() + 4
                    while not (rows := collect(events(journal), project.name, {"fast"})):
                        if hook.poll() is not None or time.monotonic() >= deadline:
                            self.fail("real fast hook did not complete HTTP")
                        time.sleep(.02)
                    from compose_pair import read_service
                    reply = read_service(project.name, ports["fast"])
                    match_http("fast", project.name, rows["fast"], reply)
                    for key, value in [("app", "other"), ("version", "slow"), ("requests", 1),
                                       ("instance", "00000000-0000-0000-0000-000000000000")]:
                        with self.subTest(key=key), self.assertRaises(ValueError):
                            match_http("fast", project.name, rows["fast"], dict(reply, **{key: value}))
                    hook.terminate()
                    hook.wait(timeout=4)
            finally:
                server.terminate()
                server.wait(timeout=4)

    def test_cli_must_reap_live_hook_before_fixture_fallback(self):
        for leak in (False, True):
            with self.subTest(leak=leak), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                pidfile = work / "child"
                def check():
                    with owned_process([sys.executable, "-I", __file__, "control-parent", str(pidfile), str(leak)],
                                       work/"capture") as proc:
                        deadline = time.monotonic() + 5
                        while not pidfile.exists() or not pidfile.read_text():
                            if time.monotonic() >= deadline:
                                self.fail("control child did not start")
                            time.sleep(.02)
                        interrupt(proc, int(pidfile.read_text()))
                    return proc.pid
                if leak:
                    with self.assertRaisesRegex(RuntimeError, "left a member"):
                        check()
                    with self.assertRaises(ProcessLookupError):
                        os.kill(int(pidfile.read_text()), 0)
                else:
                    pgid = check()
                    with self.assertRaises(ProcessLookupError):
                        os.killpg(pgid, 0)


if __name__ == "__main__":
    if sys.argv[1:2] == ["control-parent"]:
        child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"])
        def leave(*_):
            if sys.argv[3] == "False":
                child.terminate()
                child.wait(timeout=4)
            sys.exit(0)
        signal.signal(signal.SIGINT, leave)
        Path(sys.argv[2]).write_text(str(child.pid))
        signal.pause()
    else:
        unittest.main()
