"""Offline app_state controls. Substitute Linux observations at their I/O boundaries."""
import contextlib
import errno
import hashlib
import io
import json
import os
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import MagicMock, patch


app_state = runpy.run_path(str(Path(__file__).with_name("bridge_runtime.py")))["app_state"]


class BridgeObserverTests(unittest.TestCase):
    def observe(self, mode, published=False):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            app = "bridge-control"
            (root / app).mkdir()
            task_root = root / "proc/42/root"
            payload = task_root / "tmp/bridge-file/payload.bin"
            payload.parent.mkdir(parents=True)
            payload.write_bytes(b"observer control")
            state = root / "avahi"
            proxy = state / "proxy/system_bus_socket"
            proxy.parent.mkdir(parents=True)
            proxy.touch()
            bus = task_root / "var/run/dbus/system_bus_socket"
            bus.parent.mkdir(parents=True)
            os.link(proxy, bus)

            def path(first, *rest):
                return root.joinpath(str(first).lstrip("/"), *rest)

            ip, gateway = "10.1.0.2", "10.1.0.1"
            route = dict(dev="eth0", gateway=gateway, prefsrc=ip)
            bridge = "wendy-" + hashlib.sha256(app.encode()).hexdigest()[:8]
            owner_hash = hashlib.sha256(f"wendy-{app}/{app}_web/eth0".encode()).hexdigest()
            row = dict(ip=ip, gateway=gateway, bridge=bridge, process=[42, 100])
            listener = dict(port=8080, inode=102)
            observations = {
                ("iptables", "-t", "filter", "-S", "WENDY-BRIDGE-INTERNET"):
                    f"-A WENDY-BRIDGE-INTERNET -i {bridge} -s {ip}/32 --comment wendy-bridge-internet:{owner_hash} -j ACCEPT",
                ("nsenter", "-t", "42", "-n", "ip", "-j", "-4", "route", "get", "192.0.2.2"): json.dumps([route]),
                ("ss", "-H", "-lnt", "sport = :8080"): "",
            }
            sockets = MagicMock()
            connect = sockets.socket.return_value.__enter__.return_value.connect_ex
            connect.return_value = 0 if published else errno.ECONNREFUSED
            io_globals = dict(net=dict(service_network=lambda *a, **kw: row,
                                       wait_for_offline_listener=lambda r: listener),
                              output=lambda *args: observations[args], Path=path,
                              avahi_state=lambda name: state, socket=sockets)
            stdout = io.StringIO()
            receipt = root / app / "network.json"
            with patch.dict(app_state.__globals__, io_globals), \
                 patch.object(Path, "is_socket", autospec=True, side_effect=lambda p: p == bus), \
                 contextlib.redirect_stdout(stdout):
                if published:
                    with self.assertRaisesRegex(RuntimeError, "expected refusal"):
                        app_state(app, mode)
                    self.assertFalse(receipt.exists())
                    return
                app_state(app, mode)

            saved = json.loads(receipt.read_text())["web"]
            self.assertEqual(saved, json.loads(stdout.getvalue()))
            self.assertEqual(saved["listener"], listener)
            self.assertEqual(saved["fileSHA256"], hashlib.sha256(payload.read_bytes()).hexdigest())
            addresses = ["127.0.0.1", gateway]
            if mode == "egress":
                addresses.append("192.0.2.1")
                self.assertEqual(saved["endpointRoute"], route)
                self.assertNotIn("busInode", saved)
            else:
                self.assertEqual(saved["busInode"], proxy.stat().st_ino)
                self.assertNotIn("endpointRoute", saved)
            self.assertEqual(saved["refused"], addresses)
            self.assertEqual([call.args[0] for call in connect.call_args_list], [(a, 8080) for a in addresses])

    def test_egress_receipt(self):
        self.observe("egress")

    def test_avahi_receipt(self):
        self.observe("avahi")

    def test_published_listener_rejected(self):
        self.observe("egress", published=True)


if __name__ == "__main__":
    unittest.main()
