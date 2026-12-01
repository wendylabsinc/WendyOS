"""CLI-only Linux Landlock TCP policy; fail closed unless ABI4 is available.

Kernel6.8 userspace-api/landlock.html defines CONNECT_TCP and the port rule.
Only TCP443 is allowed; the separately running Agent remains unrestricted.
No filesystem policy, credentials, payload capture or authorization bypass.
"""
import ctypes
import errno
import hashlib
import json
import os
from pathlib import Path
import platform
import socket
import sys

STATUS = {'step': 'arguments', 'abi': None}


class Ruleset(ctypes.Structure):
    _fields_ = [('filesystem', ctypes.c_uint64), ('network', ctypes.c_uint64)]


class Port(ctypes.Structure):
    _fields_ = [('access', ctypes.c_uint64), ('port', ctypes.c_uint64)]


def install():
    STATUS.update(step='platform', abi=None)
    assert platform.system() == 'Linux' and platform.machine() == 'aarch64'
    libc = ctypes.CDLL(None, use_errno=True); libc.syscall.restype = ctypes.c_long
    abi = libc.syscall(444, None, 0, 1)
    STATUS.update(step='abi', abi=abi)
    assert abi >= 4, 'Linux Landlock ABI4 TCP restriction is required; no degraded mode'
    ruleset = Ruleset(0, 2)  # LANDLOCK_ACCESS_NET_CONNECT_TCP
    STATUS['step'] = 'create-ruleset'
    fd = libc.syscall(444, ctypes.byref(ruleset), ctypes.sizeof(ruleset), 0)
    assert fd >= 0, 'Landlock ruleset creation failed'
    try:
        port = Port(2, 443)
        STATUS['step'] = 'add-port-rule'
        assert libc.syscall(445, fd, 2, ctypes.byref(port), 0) == 0, 'Landlock port rule failed'
        STATUS['step'] = 'no-new-privileges'
        assert libc.prctl(38, 1, 0, 0, 0) == 0, 'no_new_privs failed'
        STATUS['step'] = 'restrict-self'
        assert libc.syscall(446, fd, 0) == 0, 'Landlock restriction failed'
    finally:
        os.close(fd)
    return abi


def probe(address):
    host, text = address.rsplit(':', 1); port = int(text)
    assert host == '127.0.0.1' and 0 < port < 65536 and port != 443
    # This is an owned, actually listening Agent endpoint, never a dead-port oracle.
    with socket.create_connection((host, port), timeout=2):
        pass
    abi = install()
    with socket.socket() as sock:
        sock.settimeout(2)
        result = sock.connect_ex((host, port))
    assert result == errno.EACCES, 'Expected actual policy denial, not generic network failure'
    return dict(abi=abi, unrestrictedReachable=True, guardedErrno=result, allowedTCPPorts=[443], target=address)


def main(args):
    if len(args) == 2 and args[0] == 'probe':
        print(json.dumps(probe(args[1])))
        return
    assert len(args) >= 3 and args[0] == 'exec'
    receipt, binary, *argv = args[1:]
    binary = Path(binary)
    assert binary.is_absolute() and binary.is_file() and not binary.is_symlink()
    digest = hashlib.sha256(binary.read_bytes()).hexdigest()
    abi = install()
    ticks = int(Path('/proc/self/stat').read_text().rsplit(')', 1)[1].split()[19])
    fd = os.open(receipt, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, 'w') as stream:
        json.dump(dict(pid=os.getpid(), startTicks=ticks, abi=abi, allowedTCPPorts=[443],
                       cliSHA256=digest, policyInstalled=True), stream)
    # Exec keeps the observed PID/birth and policy on the genuine instrumented CLI.
    os.execve(str(binary), [str(binary), *argv], dict(os.environ))


if __name__ == '__main__':
    try:
        main(sys.argv[1:])
    except BaseException as error:
        print(json.dumps(dict(phase='cli-tcp443-policy', failureClass=type(error).__name__,
                              errno=ctypes.get_errno(), **STATUS)), file=sys.stderr)
        sys.exit(1)
