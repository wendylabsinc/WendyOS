"""Uses the real Go production journal helper; no mock persistence."""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import signal
import sys
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("cooperation_recording", Path(__file__).parents[1] / "recording.py")
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
HELPER = os.environ.get("WENDY_COOPERATION_RECORD", "/tmp/wendy-cooperation-record")


@unittest.skipUnless(Path(HELPER).is_file(), "build go/simulator/cooperation-record first")
class RecordingTests(unittest.TestCase):
    def test_real_bytes_multichunk_restart_and_truth_separation(self):
        with tempfile.TemporaryDirectory() as root:
            r = module.Recorder(root, helper=HELPER)
            rid = r.record("frame", {"encoding": "rgb8", "shape": [90,160,3]}, 123456, 2,
                           blobs={"rgb": bytes(range(256))*300, "empty": b""})
            r.record("truth", {"target": [2,1]}, 123456, 2, truth=True)
            report = r.close()
            self.assertTrue(report["passed"])
            self.assertEqual(report["blobs_verified"], 2)
            self.assertEqual(report["records"], {"sensors":3,"truth":1})
            resumed = module.Recorder(root, helper=HELPER)
            rid2 = resumed.record("pose", {"estimated": [1,2]}, 124000, 2)
            self.assertEqual(rid.split("/")[0], rid2.split("/")[0])
            self.assertGreater(int(rid2.split("/")[1]), int(rid.split("/")[1]))
            report2 = resumed.close()
            self.assertEqual(report2["records"]["sensors"],4)
            path = Path(report2["export_directory"]) / "sensors.wdr"
            raw = bytearray(path.read_bytes()); raw[-1] ^= 1; path.write_bytes(raw)
            failure = subprocess.run([HELPER,"--verify-dir",report2["export_directory"]],capture_output=True)
            self.assertNotEqual(failure.returncode,0)

    def test_lost_ack_replays_identical_id_and_rejects_bad_time(self):
        with tempfile.TemporaryDirectory() as root:
            r = module.Recorder(root, helper=HELPER)
            original_flush = r.flush
            r.flush = lambda: None
            rid = r.record("task", {"state":"started"}, 100, 0)
            pending = next(r.outbox.glob("*.json")); content = pending.read_bytes()
            r.flush = original_flush
            r.flush()
            # Simulate crash after durable commit but before producer removes outbox.
            pending.write_bytes(content)
            r.flush()
            self.assertEqual(r.close()["records"]["sensors"],1)
            resumed = module.Recorder(root, helper=HELPER)
            with self.assertRaises(ValueError):
                resumed.record("frame",{},-1,0)
            with self.assertRaises(ValueError):
                resumed.record("truth",{},1,0)
            resumed.close()

    def test_abort_retains_outbox_and_single_writer(self):
        with tempfile.TemporaryDirectory() as root:
            r = module.Recorder(root, helper=HELPER)
            with self.assertRaises(BlockingIOError):
                module.Recorder(root, helper=HELPER)
            r.flush = lambda: None
            rid = r.record("lidar", {"units":"m"}, 900, 3, blobs={"ranges":b"1234"})
            self.assertEqual(len(list(r.outbox.glob("*.json"))),2)
            r.abort()
            resumed = module.Recorder(root, helper=HELPER)
            self.assertEqual(resumed.flush()["pending"],0)
            report = resumed.close()
            self.assertEqual(report["records"]["sensors"],2)
            self.assertEqual(report["blobs_verified"],1)

    def test_terminal_interrupt_allows_durable_export(self):
        # A terminal sends SIGINT to the entire foreground process group.
        # The journal helper must survive until its owner closes stdin.
        with tempfile.TemporaryDirectory() as root:
            script = '''
import json, signal, sys
from recording import Recorder
r = Recorder(sys.argv[1], helper=sys.argv[2])
r.record("pose", {"estimated": [1,2]}, 100, 1)
def finish(*_):
    print(json.dumps(r.close()), flush=True)
    raise SystemExit(0)
signal.signal(signal.SIGINT, finish)
print("ready", flush=True)
signal.pause()
'''
            worker = subprocess.Popen([sys.executable,"-c",script,root,HELPER],
                cwd=Path(__file__).parents[1], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                text=True,start_new_session=True)
            try:
                self.assertEqual(worker.stdout.readline().strip(),"ready")
                os.killpg(worker.pid,signal.SIGINT)
                out,err=worker.communicate(timeout=15)
                self.assertEqual(worker.returncode,0,err)
                self.assertTrue(json.loads(out)["passed"])
            finally:
                if worker.poll() is None:
                    worker.kill()
                    worker.wait()


if __name__ == "__main__":
    unittest.main()
