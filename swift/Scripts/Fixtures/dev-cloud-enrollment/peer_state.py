"""Read-only public observation inside one p18-owned issuance guest.

The role-local service supplies the actual running Agent PID/birth and digest.
It owns installation, start/restart and private state; this inspector neither
starts processes nor reads a device private key or operator profile.
"""
import argparse
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import stat
import sys
import uuid

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location('dev_peer_public_contract', Path(__file__).with_name('peer_lifecycle.py'))
p = importlib.util.module_from_spec(spec); spec.loader.exec_module(p)
j = p.j
GUEST_ROOT = Path('/var/lib/wendy-e2e-dev-peers')
PROC = Path('/proc')


def observe(role, generation, pid, birth, binary_sha):
    j.require(role in p.ADDRESSES and str(uuid.UUID(generation)) == generation and uuid.UUID(generation).int,
              'Exact peer role/generation required')
    root = GUEST_ROOT/generation/role
    config = root/'agent-config'
    for path in (root, config):
        info = path.lstat()
        j.require(stat.S_ISDIR(info.st_mode) and not path.is_symlink() and info.st_uid == os.getuid()
                  and stat.S_IMODE(info.st_mode) == 0o700, 'Owned private peer state required')
    proc = PROC/str(pid)
    process_birth = lambda: int((proc/'stat').read_text().rsplit(')', 1)[1].split()[19])
    j.require(type(pid) is int and pid > 1 and process_birth() == birth, 'Actual Agent birth required')
    uid = next(line for line in (proc/'status').read_text().splitlines() if line.startswith('Uid:'))
    j.require(uid.split()[1:] == [str(os.getuid())]*4, 'Expected owned Agent UID')
    environment = dict(field.split(b'=', 1) for field in (proc/'environ').read_bytes().split(b'\0') if field)
    j.require(environment.get(b'WENDY_CONFIG_PATH') == os.fsencode(config)
              and environment.get(b'WENDY_AGENT_PORT') == b'50051', 'Actual peer config/port required')
    j.require(all(key not in environment for key in (b'WENDY_CONFIG_DIR', b'WENDY_AUTH_TOKEN', b'WENDY_API_KEY')),
              'Operator environment forbidden in Agent')
    executable = proc/'exe'
    j.require(hashlib.sha256(executable.read_bytes()).hexdigest() == binary_sha, 'Actual current Agent digest required')
    provisioning = config/'provisioning.json'
    state = {}
    if provisioning.exists():
        info = provisioning.lstat()
        j.require(stat.S_ISREG(info.st_mode) and not provisioning.is_symlink() and info.st_nlink == 1
                  and info.st_uid == os.getuid() and stat.S_IMODE(info.st_mode) == 0o600
                  and info.st_size <= 65536, 'Owned bounded provisioning state required')
        fd = os.open(provisioning, os.O_RDONLY | os.O_NOFOLLOW)
        with os.fdopen(fd, 'rb') as stream:
            actual = os.fstat(stream.fileno())
            j.require((actual.st_dev, actual.st_ino) == (info.st_dev, info.st_ino), 'Provisioning replaced')
            raw = stream.read(65537)
        j.require(len(raw) <= 65536, 'Oversized provisioning state')
        state = j.load(raw)
    j.require(type(state) is dict and type(state.get('enrolled', False)) is bool and not state.get('keyPem'),
              'Expected normal file-held device key')
    enrolled = state.get('enrolled', False)
    identity, pem = state.get('principalURI', ''), state.get('certPem', '')
    if enrolled:
        j.require(state.get('cloudHost') == j.ENDPOINT and j.certificate(pem)['principal'] == identity,
                  'Exact issued Dev leaf required')
    else:
        j.require(not any(state.get(k) for k in ('principalURI', 'certPem', 'chainPem', 'cloudHost', 'acmeDirectoryURL')),
                  'Open state retained issued identity')
    present = [name for name in j.ENROLLMENT_KEYS if os.path.lexists(config/name)]
    j.require(process_birth() == birth, 'Agent changed during observation')
    return dict(role=role, generation=generation, bootId=(PROC/'sys/kernel/random/boot_id').read_text().strip(),
                agentPID=pid, startTicks=birth, binarySHA256=binary_sha, address=p.ADDRESSES[role],
                enrolled=enrolled, principal=identity, pemCertificate=pem, enrollmentKeysPresent=present)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--role', choices=['A', 'B'], required=True)
    parser.add_argument('--generation', required=True)
    parser.add_argument('--agent-pid', type=int, required=True)
    parser.add_argument('--start-ticks', type=int, required=True)
    parser.add_argument('--binary-sha256', required=True)
    args = parser.parse_args()
    try:
        row = observe(args.role, args.generation, args.agent_pid, args.start_ticks, args.binary_sha256)
        print('DEV-PEER-STATE ' + json.dumps(row, separators=(',', ':')), flush=True)
        return 0
    except BaseException as error:
        # Exception values or source data can contain private material.
        print(json.dumps(dict(phase='public-peer-observation', failureClass=type(error).__name__)), file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
