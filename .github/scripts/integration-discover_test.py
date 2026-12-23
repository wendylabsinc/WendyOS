#!/usr/bin/env python3
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location(
    "discovery", Path(__file__).with_name("integration-discover.py")
)
discovery = importlib.util.module_from_spec(spec)
spec.loader.exec_module(discovery)


class DiscoveryTests(unittest.TestCase):
    def discover_process(self, devices, required=True):
        with tempfile.TemporaryDirectory() as directory:
            cli = Path(directory) / "wendy-fixture"
            cli.write_text('''#!/usr/bin/env python3
import json, os, sys
devices = json.loads(os.environ["FIXTURE_DEVICES"])
args = sys.argv[1:]
if "--device" in args:
    with open(os.environ["PROBES"], "a") as log:
        print(args[args.index("--device") + 1], file=log)
if args[0] == "discover":
    print(json.dumps({"lanDevices": [{"hostname": name, "isWendyDevice": True} for name in devices]}))
elif args[:2] == ["device", "info"]:
    device = devices[args[args.index("--device") + 1]]
    if "error" in device:
        print("private diagnostic", file=sys.stderr)
        print(json.dumps({"error": {"code": device["error"], "message": "private message"}}), file=sys.stderr)
        sys.exit(10)
    print(json.dumps({"deviceType": device["type"]}))
elif args[:3] == ["device", "apps", "list"]:
    device = devices[args[args.index("--device") + 1]]
    if not device.get("authorized", True): sys.exit(1)
    print("[]")
else:
    sys.exit("unexpected operation: " + repr(args))
''')
            cli.chmod(0o755)
            args = [os.sys.executable, str(Path(__file__).with_name("integration-discover.py")), "--wendy", str(cli)]
            if required:
                args.append("--require-platforms")
            probes = Path(directory) / "probes"
            probes.touch()
            env = dict(os.environ, FIXTURE_DEVICES=json.dumps(devices), PROBES=str(probes))
            result = subprocess.run(args, env=env, capture_output=True, text=True, timeout=15)
            for host in probes.read_text().splitlines():
                self.assertTrue(host.startswith("ci-"), f"probed ineligible device {host}")
            return result

    def test_cli_gate_accepts_renamed_thor_and_refuses_missing_or_inaccessible_families(self):
        devices = {"developer-thor.local": {"type": "jetson-agx-thor"},
                   "ci-renamed-pi.local": {"type": "raspberry-pi-5"},
                   "ci-renamed-thor.local": {"type": "jetson-agx-thor"},
                   "ci-renamed-iq.local": {"type": "dragonwing-iq-8275"}}
        result = self.discover_process(devices)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout),
                         ["ci-renamed-pi.local", "ci-renamed-thor.local", "ci-renamed-iq.local"])
        for state in ("missing", "unauthorized"):
            with self.subTest(state=state):
                incomplete = dict(devices)
                if state == "missing":
                    del incomplete["ci-renamed-thor.local"]
                else:
                    incomplete["ci-renamed-thor.local"] = {"type": "jetson-agx-thor", "authorized": False}
                failed = self.discover_process(incomplete)
                self.assertEqual(failed.returncode, 1, failed.stderr)
                self.assertEqual(failed.stdout, "")
                self.assertIn("no accessible ci- device for required platform(s): jetson", failed.stderr)
                discovery_only = self.discover_process(incomplete, required=False)
                self.assertEqual(discovery_only.returncode, 0, discovery_only.stderr)
                self.assertEqual(json.loads(discovery_only.stdout), ["ci-renamed-pi.local", "ci-renamed-iq.local"])

    def test_misnamed_pi_is_explained_but_never_probed(self):
        result = self.discover_process({"wendyos-ci-pi4.local": {"type": "raspberry-pi-4"}})
        self.assertEqual(result.returncode, 1)
        self.assertIn("CI requires a hostname starting with ci-", result.stderr)
        self.assertIn("raspberry-pi", result.stderr)
        self.assertNotIn("wendyos-ci-pi4.local", result.stderr)

    def test_probe_logs_only_known_error_codes_and_failed_step(self):
        result = self.discover_process({
            "ci-mesh.local": {"error": "device_identity_mismatch"},
            "ci-other.local": {"error": "private code"},
            "ci-pi.local": {"type": "raspberry-pi-4", "authorized": False},
        }, required=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), [])
        self.assertIn("ci-mesh.local (device info: device_identity_mismatch)", result.stderr)
        self.assertIn("ci-other.local (device info: exit 10)", result.stderr)
        self.assertIn("ci-pi.local (device apps list: exit 1)", result.stderr)
        self.assertNotIn("private", result.stderr)

    def test_unrecognized_diagnostics_fall_back_to_the_exit_status(self):
        for stderr in (None, "private text", "{}", '{"error":{"code":["private"]}}'):
            with self.subTest(stderr=stderr):
                error = subprocess.CalledProcessError(10, "wendy", stderr=stderr)
                self.assertEqual(discovery.probe_failure(error), "exit 10")

    def test_selects_renamed_devices_and_all_required_families(self):
        devices = [("ci-new-pi.local", "raspberry-pi"),
                   ("ci-new-thor.local", "jetson"),
                   ("ci-iq8.local", "qualcomm")]
        self.assertEqual(discovery.select(devices, True), [d[0] for d in devices])

    def test_required_families_take_priority_over_matrix_limit(self):
        devices = [(f"ci-other-{i}.local", None) for i in range(20)]
        devices += [(f"ci-{family}.local", family) for family in discovery.REQUIRED]
        selected = discovery.select(devices, True)
        self.assertEqual(len(selected), 20)
        for family in discovery.REQUIRED:
            self.assertIn(f"ci-{family}.local", selected)

    def test_missing_platform_fails_gate_but_allows_discovery_only(self):
        devices = [("ci-thor.local", "jetson")]
        with self.assertRaisesRegex(ValueError, "raspberry-pi, qualcomm"):
            discovery.select(devices, True)
        self.assertEqual(discovery.select(devices, False), ["ci-thor.local"])
        with self.assertRaises(ValueError):
            discovery.select([], True)

    def test_candidates_validate_and_deduplicate_advertisements(self):
        devices = [{"hostname": host, "isWendyDevice": True} for host in
                   ["CI-New-Pi.local", "ci-new-pi.local", "my-ci-pi.local", "citrus.local",
                    "--help", "ci-a;whoami", "ci-a\nb", "192.0.2.1", None]]
        devices.append({"hostname": "ci-not-wendy.local", "isWendyDevice": False})
        devices.append({"displayName": "ci-desk", "ipAddress": "192.0.2.2", "isWendyDevice": True})
        self.assertEqual(discovery.candidates({"lanDevices": devices}), ["ci-new-pi.local"])
        self.assertEqual(discovery.candidates({"lanDevices": None}), [])

    def test_platform_names(self):
        for kind, family in [("raspberry-pi-3", "raspberry-pi"),
                             ("raspberry-pi-5", "raspberry-pi"),
                             ("jetson-agx-thor", "jetson"),
                             ("jetson-orin-nano", "jetson"),
                             ("dragonwing-iq-8275", "qualcomm"),
                             ("dragonwing-iq-9075", "qualcomm"),
                             ("qualcomm-iq8", "qualcomm"), ("x86", None)]:
            self.assertEqual(discovery.platform(kind), family)

    def test_public_info_does_not_prove_authorization(self):
        with patch.object(discovery, "cli_json", side_effect=[
            {"deviceType": "jetson-agx-thor"},
            subprocess.CalledProcessError(1, "wendy"),
        ]) as cli:
            self.assertIsNone(discovery.probe("wendy", "ci-thor.local"))
            self.assertEqual(cli.call_count, 2)
            self.assertEqual(cli.call_args.args,
                             ("wendy", "device", "apps", "list", "--device", "ci-thor.local"))

    def test_probe_uses_live_hardware_type(self):
        with patch.object(discovery, "cli_json", side_effect=[
            {"deviceType": "dragonwing-iq-8275"}, [],
        ]):
            self.assertEqual(discovery.probe("wendy", "ci-renamed.local"),
                             ("ci-renamed.local", "qualcomm"))

    def test_timed_out_device_is_skipped(self):
        with patch.object(discovery, "cli_json",
                          side_effect=subprocess.TimeoutExpired("wendy", 45)):
            self.assertIsNone(discovery.probe("wendy", "ci-offline.local"))


if __name__ == "__main__":
    unittest.main()
