"""Fixture checks for the CLI/MCP compute inventory, independent of host GPUs."""

import contextlib
import importlib.util
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

spec = importlib.util.spec_from_file_location(
    "compute", Path(__file__).with_name("compute.py")
)
compute = importlib.util.module_from_spec(spec)
spec.loader.exec_module(compute)


class ComputeTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.dev = self.root / "class/drm/card1/device"
        self.dev.mkdir(parents=True)
        self.kfd = self.root / "class/kfd/kfd/proc"
        self.kfd.mkdir(parents=True)
        (self.dev / "vendor").write_text("0x1002\n")
        (self.dev / "gpu_busy_percent").write_text("0\n")

    def snapshot(self, queries=((None, "missing"), (None, "missing"))):
        buf = io.StringIO()
        sysfs = patch.object(compute, "Path", return_value=self.root)
        smi = patch.object(compute, "query", side_effect=queries)
        with sysfs, smi, contextlib.redirect_stdout(buf):
            compute.main()
        prefix, data = buf.getvalue().split(" ", 1)
        self.assertEqual(prefix, "WENDY_JOB")
        return json.loads(data)

    def test_empty_kfd_and_zero_load(self):
        (self.dev / "mem_info_vram_total").write_text("2097152")
        (self.dev / "mem_info_vram_used").write_text("524288")
        result = self.snapshot()
        self.assertEqual(result["gpu_state"], "idle")
        self.assertEqual(result["gpu_process_count"], 0)
        self.assertNotIn("warnings", result)
        (gpu,) = result["gpus"]
        self.assertEqual(gpu["memory_total_mib"], 2)
        self.assertEqual(gpu["memory_used_mib"], 0.5)
        self.assertEqual(gpu["utilization_percent"], 0)

    def test_zero_load_with_clients_is_busy_and_bounded(self):
        for pid in range(10, 22):
            (self.kfd / str(pid)).mkdir()
        result = self.snapshot()
        self.assertEqual(result["gpu_state"], "busy")
        self.assertEqual(result["gpu_process_count"], 12)
        self.assertEqual(len(result["gpu_processes"]), 8)
        for client in result["gpu_processes"]:
            self.assertIn(client["pid"], range(10, 22))
            self.assertIsNone(client["name"])
            self.assertIsNone(client["memory_mib"])
        self.assertTrue(result["warnings"])

    def test_missing_kfd_never_means_zero_clients(self):
        self.kfd.rmdir()
        result = self.snapshot()
        self.assertEqual(result["gpu_state"], "unknown")
        self.assertIsNone(result["gpu_process_count"])
        self.assertTrue(result["warnings"])
        (self.dev / "gpu_busy_percent").write_text("7")
        self.assertEqual(self.snapshot()["gpu_state"], "busy")

    def test_partial_and_invalid_telemetry(self):
        load = self.dev / "gpu_busy_percent"
        load.unlink()
        self.assertEqual(self.snapshot()["gpu_state"], "unknown")
        for value in ["", "N/A", "101", "-1", "0.1"]:
            load.write_text(value)
            result = self.snapshot()
            self.assertEqual(result["gpu_state"], "unknown")
            self.assertIsNone(result["gpus"][0]["utilization_percent"])
        load.write_text("0")
        for entry in ["unexpected", "0", "99999999999"]:
            (self.kfd / entry).mkdir()
            result = self.snapshot()
            self.assertIsNone(result["gpu_process_count"])
            self.assertEqual(result["gpu_state"], "unknown")
            (self.kfd / entry).rmdir()

    def test_invalid_vram_is_not_reported_as_capacity(self):
        used, total = self.dev / "mem_info_vram_used", self.dev / "mem_info_vram_total"
        for value in ["0", "1", "unknown", "-1", str(2**63)]:
            total.write_text(value)
            used.write_text("2")
            gpu = self.snapshot()["gpus"][0]
            self.assertIsNone(gpu["memory_used_mib"])
            self.assertIsNone(gpu["memory_total_mib"])
        total.write_text("1048576")
        used.write_text("-1")
        gpu = self.snapshot()["gpus"][0]
        self.assertEqual(gpu["memory_total_mib"], 1)
        self.assertIsNone(gpu["memory_used_mib"])

    def test_limit_gpu_details_but_still_count_all_loads(self):
        for index in range(2, 11):
            dev = self.root / f"class/drm/card{index}/device"
            dev.mkdir(parents=True)
            (dev / "vendor").write_text("0x1002")
            (dev / "gpu_busy_percent").write_text("100" if index == 10 else "0")
        result = self.snapshot()
        self.assertEqual(result["gpu_state"], "busy")
        self.assertTrue(result["warnings"])
        self.assertEqual(
            [gpu["name"] for gpu in result["gpus"]],
            [f"AMD card{i}" for i in range(1, 9)],
        )

    def test_multiple_cards_and_mixed_vendors(self):
        other = self.root / "class/drm/card0/device"
        other.mkdir(parents=True)
        (other / "vendor").write_text("0x1002")
        (other / "gpu_busy_percent").write_text("21")
        self.assertEqual(self.snapshot()["gpu_state"], "busy")
        (other / "vendor").write_text("0x10de")
        result = self.snapshot()
        self.assertEqual(result["gpu_state"], "unknown")
        self.assertIsNone(result["gpu_process_count"])

    def test_nvidia_results_and_query_failures_are_preserved(self):
        (self.dev / "vendor").write_text("0x10de")
        gpu = ([["GPU-1", "NVIDIA", "4", "5", "8"]], None)
        result = self.snapshot([gpu, ([["12", "test", "4"]], None)])
        self.assertEqual(result["gpu_state"], "busy")
        self.assertEqual(result["gpus"][0]["uuid"], "GPU-1")
        self.assertEqual(result["gpu_process_count"], 1)
        self.assertNotIn("warnings", result)
        self.assertEqual(self.snapshot([gpu, ([], None)])["gpu_state"], "idle")
        self.assertEqual(self.snapshot([gpu, (None, "error")])["gpu_state"], "unknown")

    def test_mixed_host_idle_nvidia_never_masks_amd(self):
        nvidia = [([["GPU-1", "NVIDIA", "0", "5", "8"]], None), ([], None)]
        result = self.snapshot(nvidia)
        self.assertEqual(result["gpu_state"], "unknown")
        self.assertIsNone(result["gpu_process_count"])
        self.assertEqual(
            [gpu["name"] for gpu in result["gpus"]], ["NVIDIA", "AMD card1"]
        )
        (self.dev / "gpu_busy_percent").write_text("97")
        result = self.snapshot(nvidia)
        self.assertEqual(result["gpu_state"], "busy")
        self.assertEqual(result["gpus"][1]["utilization_percent"], 97)

    def test_missing_vendor_and_unreadable_kfd(self):
        with patch.object(compute.os, "scandir", side_effect=PermissionError):
            self.assertEqual(self.snapshot()["gpu_state"], "unknown")
        (self.dev / "vendor").unlink()
        self.assertEqual(self.snapshot()["gpu_state"], "unknown")


if __name__ == "__main__":
    unittest.main()
