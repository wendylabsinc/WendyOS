"""Two normal Dev issuances over p18-owned guest/state handles.

No QEMU, networking, guest execution, CA or credential maintenance lives here.
The caller owns guest restart/connectivity and supplies public state files from
peer_state.py. Keep the successful local single-Agent Journey unchanged.
"""
import base64
import hashlib
import importlib.util
import os
from pathlib import Path
import re
import stat
import types
import uuid

spec = importlib.util.spec_from_file_location('dev_peer_identity_checks', Path(__file__).with_name('journey.py'))
j = importlib.util.module_from_spec(spec); spec.loader.exec_module(j)
ADDRESSES = {'A': '192.168.77.2:50051', 'B': '192.168.77.3:50051'}
STATE_FIELDS = {'role', 'generation', 'bootId', 'agentPID', 'startTicks', 'binarySHA256',
                'address', 'enrolled', 'principal', 'pemCertificate', 'enrollmentKeysPresent'}


def owned_json(path, limit=65536):
    info = path.lstat()
    j.require(stat.S_ISREG(info.st_mode) and not path.is_symlink() and info.st_nlink == 1
              and info.st_uid == os.getuid() and stat.S_IMODE(info.st_mode) == 0o600,
              'Private owned public-state file required')
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(fd, 'rb') as stream:
        opened = os.fstat(stream.fileno())
        j.require((opened.st_dev, opened.st_ino) == (info.st_dev, info.st_ino), 'Observation replaced during open')
        raw = stream.read(limit + 1)
    j.require(len(raw) <= limit, 'Oversized peer observation')
    return j.load(raw)


def owner_disks(path):
    """Consume p18 pair.identity() rows; it owns actual QMP/FD verification."""
    owners = owned_json(Path(path))
    j.require(type(owners) is dict and set(owners) == {'A', 'B'}, 'Two topology owner receipts required')
    disks = {}
    for role, row in owners.items():
        j.require(type(row) is dict and row.get('qmp') == {'name': 'mesh-' + role}
                  and type(row.get('pid')) is int and row['pid'] > 1
                  and type(row.get('startTicks')) is str and row['startTicks'].isdecimal(),
                  'Actual role-local QEMU identity required')
        files = row.get('disks')
        j.require(type(files) is dict and set(files) == {'disk.raw', 'vars.fd'}
                  and all(type(v) is list and len(v) == 2 and all(type(i) is int and i > 0 for i in v)
                          for v in files.values()), 'Actual private writable disk identities required')
        disks[role] = files
    j.require(len({tuple(d) for row in disks.values() for d in row.values()}) == 4
              and owners['A']['pid'] != owners['B']['pid'], 'Aliased guest owners/disks')
    return disks


def public_key(pem):
    """Extract public SPKI bytes for distinct-key comparison, not authentication."""
    der = base64.b64decode(''.join(pem.splitlines()[1:-1]), validate=True)
    j.require(len(der) < 32768, 'Bounded public certificate required')

    def tlv(data, offset):
        j.require(offset + 2 <= len(data), 'Truncated certificate')
        tag, length = data[offset:offset + 2]; end = offset + 2
        if length & 128:
            count = length & 127
            j.require(0 < count <= 3 and end + count <= len(data) and data[end] != 0,
                      'Canonical certificate length required')
            length = int.from_bytes(data[end:end + count], 'big'); end += count
            j.require(length >= 128, 'Nonminimal certificate length')
        j.require(end + length <= len(data), 'Truncated certificate value')
        return tag, data[end:end + length], end + length

    tag, body, end = tlv(der, 0)
    j.require(tag == 48 and end == len(der), 'One DER certificate required')
    tag, tbs, _ = tlv(body, 0); j.require(tag == 48, 'Certificate TBS required')
    offset = tlv(tbs, 0)[2] if tbs[0] == 160 else 0
    for _ in range(5):  # serial, signature, issuer, validity, subject
        offset = tlv(tbs, offset)[2]
    tag, _, end = tlv(tbs, offset)
    j.require(tag == 48, 'Public SPKI required')
    return tbs[offset:end]


def state_file(path, role, generation, binary_sha):
    """Only a bounded public observation; never read guest device private keys."""
    row = owned_json(path)
    j.require(type(row) is dict and set(row) == STATE_FIELDS, 'Unexpected peer observation fields')
    j.require(row['role'] == role and row['generation'] == generation
              and row['binarySHA256'] == binary_sha and row['address'] == ADDRESSES[role],
              'Peer role/generation/binary/target mismatch')
    j.require(type(row['bootId']) is str and str(uuid.UUID(row['bootId'])) == row['bootId']
              and uuid.UUID(row['bootId']).int != 0, 'Actual guest boot required')
    j.require(all(type(row[k]) is int and row[k] > 0 for k in ('agentPID', 'startTicks'))
              and type(row['enrolled']) is bool and type(row['enrollmentKeysPresent']) is list
              and all(type(k) is str and k in j.ENROLLMENT_KEYS for k in row['enrollmentKeysPresent'])
              and len(row['enrollmentKeysPresent']) == len(set(row['enrollmentKeysPresent'])),
              'Typed actual Agent/process/key observations required')
    j.require(type(row['principal']) is str and type(row['pemCertificate']) is str,
              'Public identity strings required')
    if row['enrolled']:
        j.principal(row['principal'], 'device')
        j.require(j.certificate(row['pemCertificate'])['principal'] == row['principal'], 'Installed leaf/SAN mismatch')
    else:
        j.require(not row['principal'] and not row['pemCertificate'], 'Open peer retained issued identity')
    return row


class Peer:
    # Reuse the exact normal CLI dispatch, expiry, preservation and checked
    # diagnostics code. Never use Journey's local Agent/runtime constructor.
    save = j.Journey.save
    config_view = j.Journey.config_view
    call = j.Journey.call
    roster = j.Journey.roster
    def __init__(self, pair, role, observation):
        self.pair, self.role, self.observation = pair, role, Path(observation)
        self.cli, self.config, self.config_parent_identity = pair.cli, pair.config, pair.config_identity
        self.before, self.env = pair.before, pair.env
        self.artifacts = pair.artifacts/role; self.artifacts.mkdir(mode=0o700)
        self.journal = self.artifacts/'dev-cloud-enrollment.json'
        self.agent = types.SimpleNamespace(address=ADDRESSES[role])
        self.calls = []
        self.state = dict(role=role, runUUID=pair.generation, name=f'e2e-dev-mesh-{pair.generation}-{role.lower()}',
                          cloud=j.ENDPOINT, tenant=j.TENANT, cloudMayExist=False,
                          guestDisks=pair.disks[role],
                          freshStateVerified=False,
                          enrollmentAttempts=0, enrollmentInvocations=0, retirementAttempts=0,
                          retirementInvocations=0, signedRetirementVerified=False, verifiedRetired=False)
        self.save()

    def snapshot(self):
        return state_file(self.observation, self.role, self.pair.generation, self.pair.agent_sha)

    def installed(self):
        row = self.snapshot()
        j.require(row['enrolled'], 'Peer must be genuinely Enrolled')
        leaf = j.certificate(row['pemCertificate'])
        j.require((leaf['expires'] - j.dt.datetime.now(j.dt.timezone.utc)).total_seconds() > j.FOLLOWUP_WINDOW_SECONDS,
                  'Device leaf has insufficient measurement/cleanup headroom')
        return row, leaf

    def enroll(self):
        j.require(not self.state['enrollmentAttempts'], 'No second enrollment attempt')
        row = self.snapshot()
        if row['enrolled'] or row['enrollmentKeysPresent']:
            self.state['unownedStateObserved'] = True; self.save()
        j.require(not row['enrolled'] and not row['enrollmentKeysPresent'], 'Fresh guest state required')
        j.require(j.load(self.call(['device', 'access']).stdout).get('shape') == 'open', 'Fresh peer must be Open')
        self.state['freshStateVerified'] = True; self.save()
        roster = self.roster()
        j.require(not any(r.get('name') == self.state['name'] for r in roster), 'Run-owned name exists')
        previous = {r['id'] for r in roster}
        self.state.update(cloudMayExist=True, enrollmentAttempts=1); self.save()
        result = self.call(['device', 'enroll', '--name', self.state['name'], '--cloud-grpc', j.ENDPOINT], success=False)
        reserved = re.findall(r'cloud://' + re.escape(j.ENDPOINT) + '/tenant/' + j.TENANT + r'/asset/([0-9a-f-]{36})', result.stderr)
        if len(set(reserved)) == 1:
            self.state['reservedAssetId'] = reserved[0]; self.save()
        j.require(result.returncode == 0, 'Enrollment failed; preserve exact uncertain peer, no retry')
        identity, device, asset = j.enrollment_result(result.stdout, self.state['name'])
        # Preserve the returned binding even when a later independent check fails.
        self.state.update(principal=identity, deviceId=device, assetId=asset); self.save()
        j.require(asset not in previous, 'Enrollment returned a pre-existing asset')
        row, leaf = self.installed()
        j.require(leaf['principal'] == identity, 'CLI identity differs from installed peer leaf')
        self.state.update(leaf={k: leaf[k] for k in ('principal', 'fingerprint', 'serial')},
                          enrolledAgent={k: row[k] for k in ('bootId', 'agentPID', 'startTicks')})
        self.save()
        self.state['publicKeySHA256'] = hashlib.sha256(public_key(row['pemCertificate'])).hexdigest(); self.save()
        j.selected(self.roster(), self.state['name'], asset, device)
        j.require(j.load(self.call(['device', 'access']).stdout).get('shape') == 'enrolled', 'Live peer must be Enrolled')
        checked = j.load(self.call(['device', 'unenroll', '--check', '--asset-id', asset,
                                    '--cloud-grpc', j.ENDPOINT]).stdout)
        j.require(checked.get('principal') == identity and checked.get('cloudBindingVerified') is True
                  and all(checked.get(k) is False for k in ('revocationAttempted', 'assetDeleted', 'deviceReset')),
                  'Read-only retirement preflight changed the enrolled peer')
        j.require(self.installed()[1]['fingerprint'] == leaf['fingerprint'], 'Read-only check changed the installed leaf')
        j.selected(self.roster(), self.state['name'], asset, device)

    def verify_after_reboot(self, expected_boot, owners):
        self.pair.verify_owners(owners)
        row, leaf = self.installed()
        j.require(self.state.get('leaf') and all(leaf[k] == self.state['leaf'][k]
                  for k in ('principal', 'fingerprint', 'serial')), 'Peer identity changed across topology boot')
        j.require(row['bootId'] == expected_boot and row['bootId'] != self.state['enrolledAgent']['bootId'],
                  'Actual topology owner boot receipt required')
        self.state['measuredAgent'] = {k: row[k] for k in ('bootId', 'agentPID', 'startTicks')}; self.save()
        # Disconnection/route/FD evidence is p18's separate positive gate.
        return self.state['measuredAgent']

    def retire(self):
        j.require(self.state.get('assetId') and self.state.get('leaf')
                  and not self.state['retirementInvocations'] and self.state['retirementAttempts'] < 2,
                  'Exact issued binding and unused retirement dispatch required')
        self.state['retirementAttempts'] += 1; self.save()
        result = j.load(self.call(['device', 'unenroll', '--asset-id', self.state['assetId'],
                                   '--cloud-grpc', j.ENDPOINT, '--yes']).stdout)
        j.revoked_and_reset(result, self.state['principal'], self.state['assetId'], self.state['leaf'])
        self.state['signedRetirementVerified'] = True; self.save()
        self.verify_cloud_absence()

    def verify_cloud_absence(self):
        j.require(self.state['signedRetirementVerified'], 'Signed retirement required before absence reconciliation')
        j.require(not any(r.get('id') == self.state['assetId'] or r.get('name') == self.state['name']
                          for r in self.roster()), 'Exact retired asset remains in Cloud')
        self.state['cloudAssetAbsent'] = True; self.save()

    def verify_open_reset(self, owners):
        self.pair.verify_owners(owners)
        j.require(self.state['signedRetirementVerified'] and self.state.get('cloudAssetAbsent'),
                  'Normal exact signed retirement/Cloud absence required before reset proof')
        row = self.snapshot()
        j.require(not row['enrolled'] and not row['enrollmentKeysPresent'], 'Peer retained enrollment material')
        old = self.state.get('measuredAgent', self.state['enrolledAgent'])
        j.require(any(row[k] != old[k] for k in ('bootId', 'agentPID', 'startTicks')), 'Same-state Agent restart required')
        j.require(j.load(self.call(['device', 'access']).stdout).get('shape') == 'open', 'Reset peer did not restart Open')
        self.state.update(verifiedRetired=True, cloudMayExist=False); self.save()


class Pair:
    """p18 calls phases around its own boot/network/app lifecycle, never vice versa."""
    def __init__(self, cli, artifacts, observations, generation, agent_sha, owners):
        self.peers = {}; self.config = None; self.before = None; self.config_identity = None; self.artifacts = None
        self.initialized = False
        j.require(j.platform.system() == 'Linux' and j.platform.machine() == 'aarch64'
                  and j.platform.node() == 'lima-e2e-coverage-runtime'
                  and os.environ.get('WENDY_E2E_DEV_PEERS') == 'true', 'Explicit reserved Linux pair fixture required')
        j.require(set(observations) == {'A', 'B'} and len({Path(p).resolve() for p in observations.values()}) == 2,
                  'Two independent public state handles required')
        j.require(type(generation) is str and str(uuid.UUID(generation)) == generation and uuid.UUID(generation).int,
                  'Fresh canonical pair UUID required')
        j.require(type(agent_sha) is str and re.fullmatch('[a-f0-9]{64}', agent_sha), 'Qualified current Agent digest required')
        home = Path(os.environ['HOME'])
        j.require(home.is_absolute() and Path.cwd() == home/'work', 'Scenario-owned HOME/work required')
        self.artifacts = Path(artifacts)
        j.require(self.artifacts.is_dir() and not self.artifacts.is_symlink(), 'Existing recorder artifacts required')
        self.config = home/'.wendy/config.json'
        info = self.config.parent.lstat()
        j.require(stat.S_ISDIR(info.st_mode) and info.st_uid == os.getuid()
                  and stat.S_IMODE(info.st_mode) == 0o700, 'Owned scenario config directory required')
        self.config_identity = (info.st_dev, info.st_ino)
        self.before = j.cli_config(self.config, initial=True)
        self.cli = Path(cli)
        self.generation, self.agent_sha = generation, agent_sha
        self.disks = owner_disks(owners)
        self.env = {k: os.environ[k] for k in ('PATH', 'GOCOVERDIR')}
        self.env.update(HOME=str(home), WENDY_CONFIG_DIR=str(self.config.parent), WENDY_SECRET_STORE='file',
                        WENDY_ANALYTICS='false', WENDY_NO_UPDATE_CHECK='1', CI='1', WENDY_RUN_NO_CLOUD_FALLBACK='1')
        for role in ('A', 'B'):
            self.peers[role] = Peer(self, role, observations[role])
        self.initialized = True

    def verify_owners(self, receipt):
        j.require(owner_disks(receipt) == self.disks, 'A guest writable disk/firmware identity changed')

    def enroll(self):
        for peer in self.peers.values():
            peer.enroll()
        for field in ('assetId', 'principal', 'publicKeySHA256'):
            j.require(len({p.state[field] for p in self.peers.values()}) == 2, 'Peers share an issued identity/key')
        j.require(len({p.state['enrolledAgent']['bootId'] for p in self.peers.values()}) == 2,
                  'Separate guest kernels/boots required')
        return {r: {k: p.state[k] for k in ('assetId', 'principal', 'leaf')} for r, p in self.peers.items()}

    def retire(self):
        """Attempt each safe independent cleanup even when its sibling fails."""
        failures = []
        assets = [p.state.get('assetId') for p in self.peers.values() if p.state.get('assetId')]
        for role, peer in self.peers.items():
            if not peer.state['cloudMayExist']:
                continue
            if peer.state['signedRetirementVerified']:
                try:
                    peer.verify_cloud_absence()
                except BaseException:
                    failures.append(role + ':cloud-absence-unconfirmed')
                continue
            if not peer.state.get('leaf') or assets.count(peer.state.get('assetId')) != 1:
                failures.append(role + ':unresolved-binding'); continue
            if peer.state['retirementInvocations']:
                failures.append(role + ':uncertain-dispatched-retirement'); continue
            try:
                peer.retire()
            except BaseException:
                failures.append(role + ':retirement-unconfirmed')
        j.atomic(self.artifacts/'dev-cloud-pair-cleanup.json', dict(failures=failures))
        j.require(not failures, 'Individual retirement incomplete; preserve both exact journals')

    def close(self):
        """Remove only the CLI projection; unresolved guest disks stay with p18."""
        failures = []
        if self.config_identity:
            try:
                info = self.config.parent.lstat()
                j.require((info.st_dev, info.st_ino) == self.config_identity and stat.S_ISDIR(info.st_mode),
                          'Projection directory replaced')
                if self.before:
                    current = j.cli_config(self.config)
                    j.require(current['auth'] == self.before['auth'] and current['currentContext'] == self.before['currentContext'],
                              'Pair projection changed')
            except BaseException:
                failures.append('projection-preservation')
            finally:
                info = self.config.parent.lstat()
                j.require((info.st_dev, info.st_ino) == self.config_identity and stat.S_ISDIR(info.st_mode),
                          'Refuse redirected projection removal')
                self.config.unlink(missing_ok=True)
        unresolved = []
        for role in ('A', 'B'):
            peer = self.peers.get(role)
            # A sibling with no dispatch is not necessarily fresh or ours.
            if (peer is None or peer.state.get('freshStateVerified') is not True or peer.state.get('unownedStateObserved')
                    or (peer.state['cloudMayExist'] and not peer.state['verifiedRetired'])):
                unresolved.append(role)
        if not self.initialized:
            failures.append('constructor-incomplete')
        if self.artifacts:
            j.atomic(self.artifacts/'dev-cloud-pair-closed.json',
                     dict(limitedConfigRemoved=self.config is None or not self.config.exists(), unresolvedPeers=unresolved,
                          failures=failures, guestDisksMayBeRetired=not unresolved and not failures))
        j.require(not unresolved and not failures, 'Keep unresolved owned guests/journals; original outcome unchanged')
