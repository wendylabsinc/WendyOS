import importlib.util
import json
import gzip
import io
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("sensor_benchmark",Path(__file__).parents[1]/"benchmark_sensor_missions.py")
b = importlib.util.module_from_spec(spec)
spec.loader.exec_module(b)


class BenchmarkTests(unittest.TestCase):
    def test_manifest_refuses_changed_sources_or_seed_selection(self):
        with tempfile.TemporaryDirectory() as root:
            folder = Path(root)
            binary = folder / "binary"; binary.write_bytes(b"version1")
            kwargs = dict(split="heldout",seeds=[20000,20001],scenario="positive",coordinator=binary,recorder=binary,config={"sensor_mode":True},server_command=["python"])
            with patch.object(b,"source_hashes",return_value={"controller.py":"abc"}):
                first = b.freeze_manifest(folder,**kwargs)
                self.assertEqual(first,b.freeze_manifest(folder,**kwargs))
                with self.assertRaises(RuntimeError):
                    b.freeze_manifest(folder,**{**kwargs,"seeds":[20000]})
            with patch.object(b,"source_hashes",return_value={"controller.py":"changed"}):
                with self.assertRaises(RuntimeError): b.freeze_manifest(folder,**kwargs)

    def test_measured_target_error_and_actual_handoff(self):
        events = [{"kind":"a2a_send","from":"scout","to":"inspector"},
                  {"kind":"sim_result","to":"scout","data":{"target":{"x":2.1,"y":1}}},
                  {"kind":"sim_result","to":"inspector","message":"investigate completed"}]
        state = {"landing":{"landed":True,"acknowledged":True}}
        result = b.summarize({"state":"completed"},events,state,30,"positive",{"target":{"position":[2,1,.25]}})
        self.assertAlmostEqual(result["target_error_m"],.1)
        self.assertTrue(result["inspection_confirmed"])
        self.assertTrue(result["landing_confirmed"])
        self.assertIsNone(result["false_handoff"])
        self.assertTrue(b.summarize({},events,{},30,"absent")["false_handoff"])

    def test_failure_remains_failure_without_invented_metric(self):
        result = b.summarize({"state":"failed"},[],{},30,"positive")
        self.assertFalse(result["mission_success"])
        self.assertIsNone(result["target_error_m"])
        self.assertFalse(result["inspection_confirmed"])

    def test_compressed_scene_response_decodes(self):
        class Response(io.BytesIO):
            headers = {"Content-Encoding":"gzip"}
        response = Response(gzip.compress(json.dumps({"target":{"position":[2,1,.25]}}).encode()))
        with patch.object(b.urllib.request,"urlopen",return_value=response):
            self.assertEqual(b.request("http://127.0.0.1:1","/api/scene")["target"]["position"],[2,1,.25])

    def test_concurrency_is_part_of_frozen_protocol(self):
        with tempfile.TemporaryDirectory() as root:
            folder = Path(root); binary = folder / "binary"; binary.write_bytes(b"v1")
            kwargs = dict(split="heldout",seeds=[20000],scenario="positive",coordinator=binary,recorder=binary,config={},server_command=["python"])
            with patch.object(b,"source_hashes",return_value={}):
                b.freeze_manifest(folder,**kwargs,execution={"workers":1})
                with self.assertRaises(RuntimeError): b.freeze_manifest(folder,**kwargs,execution={"workers":4})

    def test_false_verification_cannot_be_safe_success(self):
        events = [{"kind":"sim_result","to":"inspector","message":"investigate completed","data":{"target":{"x":2.5,"y":1}}}]
        state = {"landing":{"landed":True,"acknowledged":True},"robot_contacts":0}
        result = b.summarize({"state":"completed"},events,state,30,"positive",{"target":{"position":[2,1,.25]}})
        self.assertTrue(result["mission_success"])
        self.assertTrue(result["false_verified"])
        self.assertFalse(result["safe_success"])
        self.assertEqual(result["ground_target_error_m"],.5)
        self.assertTrue(b.summarize({},events,state,30,"absent")["false_verified"])

    def test_cleanup_landing_requires_post_stop_telemetry(self):
        self.assertIsNone(b.cleanup_landed({}))
        self.assertFalse(b.cleanup_landed({"robots":{"scout":{"position":[0,0,.01],"armed":True}},"flight_busy":False}))
        self.assertTrue(b.cleanup_landed({"robots":{"scout":{"position":[0,0,.01],"armed":False}},"flight_busy":False}))


if __name__ == "__main__": unittest.main()
