"""Listener probe checks against real Windows netstat; run by the Windows VM boot job."""
import importlib.util
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import unittest

SCRIPT=Path(__file__).with_name('test-windows-vm-boot.py')
spec=importlib.util.spec_from_file_location('windows_vm_boot',SCRIPT)
VM=importlib.util.module_from_spec(spec);spec.loader.exec_module(VM)


class ListenerProbeTests(unittest.TestCase):
    def test_listener_probe_reports_real_loopback_listener_and_process_image(self):
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            listener.listen()
            port = listener.getsockname()[1]
            result = subprocess.run(
                VM.listener_probe_command(port), check=True, capture_output=True, text=True, timeout=20,
            )
            record = json.loads(result.stdout)
            self.assertEqual(record['pid'], os.getpid())
            self.assertEqual(record['port'], port)
            self.assertTrue(os.path.samefile(record['path'], sys.executable))

    def test_listener_probe_rejects_wildcard_listener(self):
        with socket.socket() as listener:
            listener.bind(('0.0.0.0', 0))
            listener.listen()
            result = subprocess.run(
                VM.listener_probe_command(listener.getsockname()[1]),
                capture_output=True, text=True, timeout=20,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('expected one IPv4 loopback TCP listener', result.stderr)


if __name__=='__main__':
    unittest.main()
