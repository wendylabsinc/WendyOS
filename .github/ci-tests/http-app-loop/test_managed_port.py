"""Offline allocator controls. Socket conflicts use real local TCP sockets."""
from contextlib import redirect_stderr
import errno
import io
from pathlib import Path
import runpy
import socket
import tempfile
import unittest
from unittest.mock import Mock, patch

allocator = runpy.run_path(str(Path(__file__).with_name("managed_port.py")))
select = allocator["select_port"]


class ManagedPortTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.settings = Path(tmp.name)
        self.ephemeral = self.settings / "ip_local_port_range"
        self.floor = self.settings / "ip_unprivileged_port_start"
        self.ephemeral.write_text("32768\t60999\n")
        self.floor.write_text("1024\n")

    def only(self, port):
        # Leave exactly one admissible port, even if the OS assigned 65535.
        self.floor.write_text(str(port))
        self.ephemeral.write_text(f"{port+1} 65535" if port < 65535 else "1 65534")

    def test_records_guest_range_and_port(self):
        log = io.StringIO()
        with redirect_stderr(log):
            port = select(self.settings, set())
        self.assertGreaterEqual(port, 1024)
        self.assertFalse(32768 <= port <= 60999)
        self.assertIn(f"port={port} ephemeral=32768-60999 firstUnprivileged=1024", log.getvalue())

    def test_excludes_the_other_service(self):
        self.only(23567)
        with self.assertRaisesRegex(RuntimeError, "0 probes"):
            select(self.settings, {23567})

    def test_no_unprivileged_port_outside_range(self):
        self.ephemeral.write_text("1024 65535")
        with self.assertRaisesRegex(RuntimeError, "0 probes"):
            select(self.settings, set())

    def test_missing_or_unreadable_kernel_settings(self):
        for path in (self.ephemeral, self.floor):
            with self.subTest(path=path):
                original = path.read_text()
                path.unlink()
                with self.assertRaises(FileNotFoundError):
                    select(self.settings, set())
                path.mkdir()
                with self.assertRaises(IsADirectoryError):
                    select(self.settings, set())
                path.rmdir()
                path.write_text(original)

    def test_invalid_kernel_settings(self):
        for path, values in [(self.ephemeral, ["", "32768", "60999 32768", "1 65536", "0 32768",
                                                "1 -1", "1 2 3", "1 x"]),
                             (self.floor, ["", "-1", "65536", "1 2"])]:
            original = path.read_text()
            for value in values:
                with self.subTest(path=path, value=value):
                    path.write_text(value)
                    with self.assertRaises(ValueError):
                        select(self.settings, set())
            path.write_text(original)

    def require_occupied(self, port):
        self.only(port)
        with self.assertRaisesRegex(RuntimeError, "no free managed HTTP port in 1 probes"):
            select(self.settings, set())

    def test_ipv4_listener_blocks_wildcard(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            sock.listen()
            self.require_occupied(sock.getsockname()[1])

    def test_ipv6_only_listener_blocks_wildcard(self):
        with socket.socket(socket.AF_INET6, socket.SOCK_STREAM) as sock:
            sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
            sock.bind(("::1", 0))
            sock.listen()
            self.require_occupied(sock.getsockname()[1])

    def test_connected_source_port_passes_old_connect_check_but_fails_bind(self):
        with socket.socket() as server, socket.socket() as client, socket.socket() as check:
            server.bind(("127.0.0.1", 0))
            server.listen()
            client.connect(server.getsockname())
            with server.accept()[0]:
                port = client.getsockname()[1]
                check.settimeout(2)
                self.assertNotEqual(check.connect_ex(("127.0.0.1", port)), 0)
                self.require_occupied(port)

    def test_unexpected_probe_error_stops_selection(self):
        probe = Mock(side_effect=PermissionError(errno.EACCES, "controlled failure"))
        with patch.dict(select.__globals__, probe=probe):
            with self.assertRaises(PermissionError):
                select(self.settings, set())
        probe.assert_called_once()


if __name__ == "__main__":
    unittest.main()
