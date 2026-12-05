"""One opt-in real Dev enroll/verify/retire journey; no synthetic authority.

Owns a loopback production Agent with a private runtime and native receipts.
Only public observations enter artifacts. Recovery Agent state stays private.
"""
import argparse
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import signal
import socket
import ssl
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit
import uuid

sys.dont_write_bytecode = True
REPO = Path(__file__).resolve().parents[4]
TENANT = '45daaa8d-c04a-44b7-929e-b70aa6c124b9'
ENDPOINT = 'api.dev.wendy.sh:443'
ROUTES = dict(cloudGRPC=ENDPOINT, cloudDashboard='https://cloud.dev.wendy.sh',
              oauthIssuer='https://auth.dev.wendy.sh/realms/konstantinsfancyorg-aafc7c12',
              oauthResource='https://cloud.dev.wendy.sh/api', oauthClientId='wendy-cli',
              pkiEndpoint='https://identity.dev.pki.wendy.sh/v1/identity/certificate',
              pkiResource='https://pki.wendy.sh/identity')
AUTH_FIELDS = set(ROUTES) | {'name', 'apiKey', 'oauthExpiresAt', 'dpopPrivateKey', 'certificates'}
CERT_FIELDS = {'pemCertificate', 'pemCertificateChain', 'pemPrivateKey', 'organizationId',
               'userId', 'assetId', 'principalUri'}
SUCCESS = 'Disposable Dev Agent identity, signed retirement and Open reset verified'
INITIAL_WINDOW_SECONDS = 35 * 60
# certrenew.go:renewLeadTime caps certificate auto-renewal at15minutes;
# auth_oidc_login.go:ensureOAuthAccessToken refreshes inside90seconds.
COMMAND_SECONDS = 120
DRAIN_SECONDS = 5
FOLLOWUP_WINDOW_SECONDS = max(15 * 60, 90) + COMMAND_SECONDS + DRAIN_SECONDS
ENROLLMENT_KEYS = ('device-key.pem', 'device-key.pem.next', 'acme-account-key.pem',
                   'acme-account-key.pem.d', 'acme-enrollment.json', 'device-encryption-key.json',
                   'device.pem', 'ca.pem', '.provisioned')


def require(ok, message):
    if not ok:
        raise AssertionError(message)


def load(raw):
    def unique(pairs):
        d = {}
        for key, value in pairs:
            require(key not in d, 'Duplicate JSON key')
            d[key] = value
        return d
    return json.loads(raw, object_pairs_hook=unique)


def principal(value, kind):
    require(type(value) is str, 'Principal must be a string')
    uri = urlsplit(value)
    fields = uri.path.split('/')
    require(uri.scheme == 'spiffe' and uri.netloc == 'wendy.sh' and not uri.query and not uri.fragment
            and len(fields) == 5 and fields[:4] == ['', 'tenant', TENANT, kind]
            and fields[4] and fields[4] not in {'.', '..'}
            and not any(c in fields[4] for c in ('%', ',', '\\'))
            and value == f'spiffe://wendy.sh/tenant/{TENANT}/{kind}/{fields[4]}',
            'Exact Dev principal required')
    if kind == 'device':
        require(str(uuid.UUID(fields[4])) == fields[4] and uuid.UUID(fields[4]).int != 0,
                'Device identity must be a canonical nonzero UUID')
    return fields[4]


def certificate(pem):
    # Public X509 metadata only. Product CLI/Agent perform chain/signature checks.
    with tempfile.NamedTemporaryFile(mode='w', prefix='dev-enroll-public-leaf-', delete=False) as f:
        path = Path(f.name)
        f.write(pem)
    try:
        info = ssl._ssl._test_decode_cert(str(path))
        uris = [value for kind, value in info.get('subjectAltName', ()) if kind == 'URI']
        require(len(uris) == 1, 'Expected one installed principal SAN')
        return dict(principal=uris[0],
                    fingerprint=hashlib.sha256(ssl.PEM_cert_to_DER_cert(pem)).hexdigest(),
                    serial=format(int(info['serialNumber'], 16), 'x'),
                    expires=dt.datetime.fromtimestamp(ssl.cert_time_to_seconds(info['notAfter']), dt.timezone.utc))
    finally:
        path.unlink()


def no_refresh_or_references(value):
    if type(value) is dict:
        for key, child in value.items():
            require('refresh' not in key.casefold() and 'registry' not in key.casefold(),
                    'Refresh/registry authority is forbidden in a CLI projection')
            no_refresh_or_references(child)
    elif type(value) is list:
        for child in value:
            no_refresh_or_references(child)
    elif type(value) is str:
        require(not value.strip().casefold().startswith(('keychain:', 'secret:', 'secret-store:', 'file:')),
                'Secret references are forbidden in a CLI projection')


def cli_config(path, initial=False):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid() and info.st_nlink == 1
            and stat.S_IMODE(info.st_mode) == 0o600, 'CLI config must be a private owned regular file')
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(fd, 'rb') as stream:
        opened = os.fstat(stream.fileno())
        require((opened.st_dev, opened.st_ino) == (info.st_dev, info.st_ino), 'CLI config changed during open')
        raw = stream.read(1024 * 1024 + 1)
    require(len(raw) <= 1024 * 1024, 'Oversized CLI config')
    cfg = load(raw)
    no_refresh_or_references(cfg)
    top = {'auth', 'currentContext', 'completionPromptDismissed', 'analytics', 'devicePins'}
    require(type(cfg) is dict and set(cfg) == top and cfg['completionPromptDismissed'] is True
            and type(cfg['analytics']) is dict and set(cfg['analytics']) == {'enabled'}
            and cfg['analytics']['enabled'] is False and type(cfg['devicePins']) is dict,
            'Unexpected limited CLI config fields/settings')
    require(type(cfg.get('auth')) is list and len(cfg['auth']) == 1, 'One Dev CLI session required')
    auth = cfg['auth'][0]
    require(type(auth) is dict and set(auth) <= AUTH_FIELDS and AUTH_FIELDS <= set(auth),
            'Unexpected or missing access-only auth fields')
    require(all(type(v) is str and v.strip() for k, v in auth.items() if k != 'certificates'),
            'Auth scalars must be nonempty strings')
    require(all(auth.get(k) == v for k, v in ROUTES.items()) and cfg.get('currentContext') == auth['name'],
            'Only the exact selected Dev context is allowed')
    require(type(auth['certificates']) is list and len(auth['certificates']) == 1,
            'One operator certificate required')
    cert = auth['certificates'][0]
    require(type(cert) is dict and set(cert) <= CERT_FIELDS and
            {'pemCertificate', 'pemCertificateChain', 'pemPrivateKey', 'organizationId', 'principalUri'} <= set(cert),
            'Unexpected or missing operator certificate fields')
    require(all((type(value) is int and value >= 0) if key in {'organizationId', 'assetId'}
                else (type(value) is str and bool(value.strip())) for key, value in cert.items()),
            'Operator certificate values must retain their exact types')
    principal(cert['principalUri'], 'operator')
    facts = certificate(cert['pemCertificate'])
    require(facts['principal'] == cert['principalUri'], 'Stored operator and structured SAN differ')
    for key in ('dpopPrivateKey',):
        require(auth[key].startswith('-----BEGIN ') and 'PRIVATE KEY-----' in auth[key], 'Inline proof key required')
    require(cert['pemPrivateKey'] == auth['dpopPrivateKey'], 'One-key CLI identity required')
    expiry = dt.datetime.fromisoformat(auth['oauthExpiresAt'].replace('Z', '+00:00'))
    current = dt.datetime.now(dt.timezone.utc)
    margin = INITIAL_WINDOW_SECONDS if initial else FOLLOWUP_WINDOW_SECONDS
    require(expiry.tzinfo is not None and (expiry-current).total_seconds() > margin
            and (facts['expires']-current).total_seconds() > margin,
            'Insufficient bounded command window; only original owner may maintain the session')
    if initial:
        require(cfg.get('devicePins') == {}, 'Fresh disposable Agent starts with no device bindings')
    for pin in cfg['devicePins'].values():
        require(type(pin) is dict and {'orgId', 'principal', 'cloudGRPC', 'assetId'} <= set(pin)
                and set(pin) <= {'orgId', 'principal', 'cloudGRPC', 'assetId', 'source'}
                and type(pin['orgId']) is int and pin['orgId'] == cert['organizationId']
                and pin['cloudGRPC'] == ENDPOINT and type(pin['assetId']) is str
                and str(uuid.UUID(pin['assetId'])) == pin['assetId'] and uuid.UUID(pin['assetId']).int != 0
                and ('source' not in pin or pin['source'] in ('cloud', 'lan', 'mdns')), 'Invalid learned Dev binding')
        principal(pin['principal'], 'device')
    return cfg


def selected(rows, name, asset=None, device=None):
    require(type(rows) is list and all(type(row) is dict for row in rows), 'Cloud roster must be an array')
    matches = [row for row in rows if row.get('name') == name]
    require(len(matches) == 1, 'Exactly the run-owned Cloud asset must exist')
    row = matches[0]
    require(type(row.get('id')) is str and str(uuid.UUID(row['id'])) == row['id'] and uuid.UUID(row['id']).int != 0,
            'Canonical nonzero asset UUID required')
    require(asset is None or row['id'] == asset, 'Cloud asset differs from the enrolled result')
    require(device is None or row.get('pkiDeviceName') == device, 'Cloud device differs from the installed leaf')
    require(row.get('selector') == f'cloud://{ENDPOINT}/tenant/{TENANT}/asset/{row["id"]}',
            'Cloud selector must preserve exact endpoint/tenant/asset')
    return row


def enrollment_result(stdout, name):
    pattern = r'Device enrolled \(name: ([^,\n]+), identity: ([^,\n]+), asset: ([^)\n]+)\)\.'
    matches = re.findall(pattern, stdout)
    require(len(matches) == 1 and matches[0][0] == name, 'Missing exact normal CLI enrollment result')
    _, identity, asset = matches[0]
    device = principal(identity, 'device')
    require(str(uuid.UUID(asset)) == asset and uuid.UUID(asset).int != 0, 'Canonical nonzero enrolled asset UUID required')
    return identity, device, asset


def revoked_and_reset(result, identity, asset, leaf):
    require(type(result) is dict and result.get('cloud') == ENDPOINT and result.get('principal') == identity
            and result.get('assetId') == asset and result.get('certificateSHA256') == leaf['fingerprint']
            and result.get('certificateSerial') == leaf['serial']
            and all(result.get(field) is True for field in ('certificateRevoked', 'assetDeleted', 'deviceReset')),
            'Signed retirement must verify this exact installed leaf, asset, revocation and reset')


def atomic(path, value):
    temporary = path.with_suffix('.next')
    fd = os.open(temporary, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o600)
    try:
        with os.fdopen(fd, 'w') as stream:
            json.dump(value, stream, indent=2); stream.write('\n'); stream.flush(); os.fsync(stream.fileno())
        os.replace(temporary, path)
    finally:
        temporary.unlink(missing_ok=True)


def checked_diagnostics(result, config, limit=8192):
    """Check immutable output before retaining bounded failure diagnostics."""
    auth, = config['auth']
    cert, = auth['certificates']
    values = set()
    for value in (auth['apiKey'], auth['dpopPrivateKey'], cert['pemPrivateKey'],
                  cert['pemCertificate'], cert['pemCertificateChain']):
        values.update((value.encode(), json.dumps(value)[1:-1].encode()))
        values.update(line.encode() for line in value.splitlines() if len(line) >= 32)
    output = [(result.stdout or '').encode(), (result.stderr or '').encode()]
    checked = output + [b''.join(output)]
    withheld = any(value in data for data in checked for value in values if value)
    withheld |= any(re.search(rb'-----BEGIN (?:[A-Z0-9 ]*PRIVATE KEY|CERTIFICATE)-----', data)
                    or re.search(rb'eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}', data)
                    for data in checked)
    record = dict(exit=result.returncode, stdoutBytes=len(output[0]), stderrBytes=len(output[1]),
                  withheldForPrivacy=bool(withheld))
    if not withheld:
        for name, data in zip(('stdout', 'stderr'), output):
            record[name] = data[:limit].decode('utf-8', errors='ignore')
            record[name + 'Truncated'] = len(data) > limit
    return record


class PrivateContainerd:
    """One genuine empty runtime for this fixture's normal reset cleanup."""
    def __init__(self, receipt):
        self.receipt, self.root, self.identity = receipt, None, None
        self.process, self.streams, self.removed = None, [], False
        self.facts = dict(nativeCapture=False, role='fixture-containerd')
        self.env = dict(PATH=os.environ['PATH'])

    def record(self):
        atomic(self.receipt, self.facts)

    def inspect(self, *args, timeout=5):
        result = subprocess.run([str(self.ctr), '--address', str(self.socket), *args],
                                env=self.env, stdin=subprocess.DEVNULL, capture_output=True,
                                text=True, timeout=timeout)
        self.facts['lastInspectionExit'] = result.returncode
        require(result.returncode == 0, 'Private containerd inspection failed')
        return result.stdout.splitlines()

    def inventory(self):
        rows = {}
        for namespace in self.inspect('namespaces', 'list', '-q'):
            rows[namespace] = {kind: len(self.inspect('--namespace', namespace, kind, 'list', '-q'))
                               for kind in ('containers', 'images', 'tasks', 'leases')}
        require(not any(count for row in rows.values() for count in row.values()),
                'The fixture-owned containerd must have no apps, images, tasks or leases')
        return rows

    def start(self):
        tools = {name: shutil.which(name) for name in ('containerd', 'ctr')}
        self.facts['missingTools'] = [name for name, path in tools.items() if not path]
        self.record()
        require(not self.facts['missingTools'], 'Dev enrollment requires genuine containerd and ctr on PATH before enrollment')
        self.ctr = Path(tools['ctr']).resolve()
        # A scenario HOME can exceed sockaddr_un's path bound. This fresh owned
        # directory deliberately stays short; it contains no operator authority.
        self.root = Path(tempfile.mkdtemp(prefix='wdy-ctr-', dir=Path('/tmp').resolve()))
        info = self.root.lstat(); self.identity = (info.st_dev, info.st_ino, info.st_uid)
        self.socket = self.root/'c.sock'
        require(len(os.fsencode(self.socket)) < 100 and stat.S_IMODE(info.st_mode) == 0o700,
                'Short private containerd socket required')
        self.facts['privateState'] = str(self.root)
        self.record()
        for name in ('root', 'state', 'home'):
            (self.root/name).mkdir(mode=0o700)
        self.env['HOME'] = str(self.root/'home')
        config = self.root/'containerd.toml'
        config.write_text('version = 2\ndisabled_plugins = ["io.containerd.grpc.v1.cri"]\n')
        config.chmod(0o600)
        for name in ('stdout', 'stderr'):
            fd = os.open(self.root/name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
            self.streams.append(os.fdopen(fd, 'wb'))
        binary = Path(tools['containerd']).resolve()
        self.facts['binarySHA256'] = {name: hashlib.sha256(Path(path).read_bytes()).hexdigest()
                                    for name, path in tools.items()}
        self.process = subprocess.Popen([str(binary), '--config', str(config), '--address', str(self.socket),
                                         '--root', str(self.root/'root'), '--state', str(self.root/'state')],
                                        env=self.env, stdin=subprocess.DEVNULL,
                                        stdout=self.streams[0], stderr=self.streams[1], start_new_session=True)
        self.facts['pid'] = self.process.pid
        proc = Path(f'/proc/{self.process.pid}/stat')
        if proc.exists():
            self.facts['startTicks'] = int(proc.read_text().rsplit(')', 1)[1].split()[19])
        self.record()
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            require(self.process.poll() is None, 'Private containerd exited before readiness')
            try:
                self.inspect('version', timeout=2)
                break
            except (AssertionError, subprocess.TimeoutExpired):
                time.sleep(.05)
        else:
            raise AssertionError('Private containerd readiness timed out')
        info = self.socket.lstat()
        require(stat.S_ISSOCK(info.st_mode) and info.st_uid == os.getuid(), 'Expected fixture-owned Unix socket')
        self.facts['socketIdentity'] = dict(dev=info.st_dev, ino=info.st_ino, uid=info.st_uid)
        self.facts['emptyBefore'] = self.inventory()
        self.record()

    def stop(self):
        if self.process is None:
            for stream in self.streams:
                stream.close()
            return
        inspection_failed, forced = False, False
        try:
            self.facts['emptyAfter'] = self.inventory()
        except BaseException:
            inspection_failed = True
        finally:
            if self.process.poll() is None:
                self.process.send_signal(signal.SIGTERM)
            try:
                code = self.process.wait(timeout=15)
            except subprocess.TimeoutExpired:
                forced = True
                os.killpg(self.process.pid, signal.SIGKILL)
                code = self.process.wait(timeout=DRAIN_SECONDS)
            self.process = None
            for stream in self.streams:
                stream.close()
            self.facts.update(exit=code, forcedCleanup=forced, inspectionFailed=inspection_failed,
                              reapedAtNs=time.time_ns())
            self.record()
        require(not inspection_failed and not forced and code == 0, 'Private containerd inventory/drain failed')

    def remove(self):
        if self.root is None or self.removed:
            return
        info = self.root.lstat()
        require(self.process is None and (info.st_dev, info.st_ino, info.st_uid) == self.identity
                and stat.S_ISDIR(info.st_mode) and not self.root.is_symlink(), 'Private runtime identity changed')
        mounts = Path('/proc/self/mountinfo')
        if mounts.exists():
            require(not any(Path(line.split()[4]) == self.root or self.root in Path(line.split()[4]).parents
                            for line in mounts.read_text().splitlines()), 'Private runtime mount remains')
        shutil.rmtree(self.root); self.removed = True
        self.facts['privateStateRemoved'] = True
        self.record()


class EnrollmentAgent:
    """One direct child in the disposable guest. Each lifetime owns its native receipt."""
    def __init__(self, root, binary, receipt, containerd_socket):
        self.root, self.binary, self.receipt = root, binary, receipt
        self.process, self.pid, self.records = None, None, []
        self.native = Path(os.environ['GOCOVERDIR'])
        self.binary_hash = hashlib.sha256(binary.read_bytes()).hexdigest()
        source = load((Path(os.environ['WENDY_E2E_RUN_DIR'])/'coverage/source.json').read_bytes())
        require(source['binaries']['wendy-agent']['sha256'] == self.binary_hash,
                "fixture Agent differs from the runner's instrumented production binary")
        # Choose the same consecutive plaintext and TLS ports as the local Agent.
        for _ in range(50):
            with socket.socket() as first, socket.socket() as second:
                first.bind(('127.0.0.1', 0))
                port = first.getsockname()[1]
                if port == 65535:
                    continue
                try:
                    second.bind(('127.0.0.1', port + 1))
                except OSError:
                    continue
                break
        else:
            raise RuntimeError('no free loopback port pair')
        self.address = f'127.0.0.1:{port}'
        self.config = root/'agent-config'
        self.config.mkdir(mode=0o700)
        (self.config/'network-access').write_text('local\n')
        home = root/'agent-home'
        home.mkdir(mode=0o700)
        self.environment = dict(PATH=os.environ['PATH'], GOCOVERDIR=str(self.native),
                                HOME=str(home), WENDY_CONFIG_PATH=str(self.config),
                                XDG_CONFIG_HOME=str(root/'xdg-config'), XDG_DATA_HOME=str(root/'xdg-data'),
                                WENDY_DATA_DIR=str(root/'episodes'), WENDY_TELEMETRY_DIR=str(root/'telemetry'),
                                WENDY_AGENT_PORT=str(port), WENDY_OTEL_PORT='0', WENDY_OTEL_HTTP_PORT='0',
                                WENDY_LOCAL_SOCKET='off', WENDY_COLLECT_DMESG='false',
                                WENDY_CONTAINERD_ADDR=str(containerd_socket), WENDY_REGISTRY_ADDR='127.0.0.1:0')

    def start(self):
        require(self.process is None, 'previous Agent process was not reaped')
        number = len(self.records) + 1
        with (self.root/f'agent-{number}.stdout.log').open('w') as stdout, \
                (self.root/f'agent-{number}.stderr.log').open('w') as stderr:
            self.process = subprocess.Popen([str(self.binary)], env=self.environment, stdout=stdout, stderr=stderr)
        self.pid = self.process.pid
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            require(self.process.poll() is None, 'production Agent exited before readiness')
            try:
                with socket.create_connection(('127.0.0.1', int(self.environment['WENDY_AGENT_PORT'])), 0.2):
                    return
            except OSError:
                time.sleep(0.05)
        raise RuntimeError('production Agent did not open its listener')

    def reap(self, restarting=False):
        if self.process is None:
            return
        process = self.process
        if not restarting and process.poll() is None:
            process.terminate()
        forced = False
        try:
            status = process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            forced = True
            process.kill()
            status = process.wait(timeout=15)
        self.process = None
        counters = sorted(p.name for p in self.native.glob(f'covcounters.*.{process.pid}.*'))
        metadata = sorted({name.split('.')[1] for name in counters})
        logs = []
        log_directory = self.receipt.parent/'fixture-agent'
        log_directory.mkdir(mode=0o700, exist_ok=True)
        for stream in ('stdout', 'stderr'):
            name = f'agent-{len(self.records) + 1}.{stream}.log'
            source = self.root/name
            require('PRIVATE KEY' not in source.read_text(), 'private key appeared in Agent logs')
            shutil.copyfile(source, log_directory/name)
            logs.append('fixture-agent/' + name)
        record = dict(participant='fixture-owned production Agent', pid=process.pid, launcherPID=process.pid,
                      binarySHA256=self.binary_hash, exit=status, forcedCleanup=forced, nativeCounters=counters,
                      metadataHashes=metadata, logs=logs, coverageRequested=True)
        self.records.append(record)
        self.receipt.write_text(json.dumps(self.records, indent=2) + '\n')
        self.pid = None
        print(json.dumps(record), flush=True)
        require(not forced and status == 0, 'Agent did not finish its normal lifecycle')
        require(counters, 'production Agent exited without native counters')
        require(all((self.native/('covmeta.' + h)).is_file() for h in metadata),
                'production Agent counters have no matching native metadata')


def no_operator_secrets(root, auth):
    # The public operator leaf necessarily participates in endpoint mTLS.
    # Its secret access/proof material must never be installed in Agent state.
    values = [auth['apiKey'].encode(), auth['dpopPrivateKey'].encode(),
              auth['certificates'][0]['pemPrivateKey'].encode()]
    for path in root.rglob('*'):
        require(not path.is_symlink(), 'Agent state contains a redirected path')
        if path.is_file():
            raw = path.read_bytes()
            require(not any(value in raw for value in values), 'Operator credential appeared in Agent state')


def installed_leaf(config):
    state = load((config/'provisioning.json').read_bytes())
    require(state.get('enrolled') is True and state.get('cloudHost') == ENDPOINT
            and not state.get('keyPem'), 'Expected actual Dev-issued enrollment with private key in its own file')
    facts = certificate(state['certPem'])
    require(facts['principal'] == state.get('principalURI'), 'Installed leaf and persisted principal differ')
    principal(facts['principal'], 'device')
    return facts


def private_observation(mode, config, source, state):
    # File custody only. The Swift scenario dispatches each public command itself.
    require(mode in ('initial', 'profile', 'leaf', 'reset', 'state'), 'unknown private observation')
    before = cli_config(source, initial=mode == 'initial')
    current = cli_config(config, initial=mode == 'initial')
    require(before['auth'] == current['auth'] and before['currentContext'] == current['currentContext'],
            'scenario projection changed')
    if mode == 'leaf':
        facts = installed_leaf(state)
        print(json.dumps({key: facts[key] for key in ('principal', 'fingerprint', 'serial')}))
    if mode in ('reset', 'state'):
        no_operator_secrets(state, current['auth'][0])
    if mode == 'reset':
        require(all(not (state/name).exists() and not (state/name).is_symlink() for name in ENROLLMENT_KEYS),
                'reset retained enrollment files')
        persisted = load((state/'provisioning.json').read_bytes())
        require(persisted.get('enrolled') is False and not any(persisted.get(k) for k in
                ('certPem', 'chainPem', 'keyPem', 'principalURI', 'acmeDirectoryURL', 'cloudHost')),
                'reset retained issued identity')


class Journey:
    def __init__(self, cli, agent_binary, artifacts):
        self.config = self.config_parent_identity = self.before = None
        self.agent = self.runtime = self.root = self.state = None
        require(platform.system() == 'Linux' and platform.machine() == 'aarch64'
                and platform.node() == 'lima-e2e-coverage-runtime', 'Disposable Ubuntu ARM64 guest required')
        require(os.environ.get('WENDY_E2E_DEV_ENROLLMENT') == 'true', 'Explicit Dev enrollment opt-in required')
        for key in ('WENDY_DEVICE', 'WENDY_AGENT_SOCKET', 'WENDY_CLOUD_INSECURE', 'WENDY_TLS_DEBUG',
                    'WENDY_E2E_CLOUD_READ_ONLY', 'WENDY_E2E_HTTP_APP', 'WENDY_E2E_LAN_READ_ONLY'):
            require(not os.environ.get(key), 'Ambient targeting or unrelated fixture opt-in refused')
        home = Path(os.environ['HOME'])
        require(home.is_absolute() and Path.cwd() == home/'work', 'Scenario-owned CLI HOME/work required')
        self.config = home/'.wendy/config.json'
        parent = self.config.parent.lstat()
        require(stat.S_ISDIR(parent.st_mode) and parent.st_uid == os.getuid()
                and stat.S_IMODE(parent.st_mode) == 0o700, 'Private scenario config directory required')
        self.config_parent_identity = (parent.st_dev, parent.st_ino)
        self.before = cli_config(self.config, initial=True)
        self.cli, self.artifacts = cli, artifacts
        require(artifacts.is_dir() and not artifacts.is_symlink(), 'Existing recorder artifacts required')
        self.journal = artifacts/'dev-cloud-enrollment.json'
        require(not self.journal.exists(), 'Prior cycle journal exists; reconcile it instead of enrolling again')
        self.root = Path(tempfile.mkdtemp(prefix='dev-cloud-agent-', dir=home))
        self.root_identity = (self.root.stat().st_dev, self.root.stat().st_ino)
        self.state = dict(runUUID=str(uuid.uuid4()), name='', cloud=ENDPOINT, tenant=TENANT,
                          cloudMayExist=False, enrollmentAttempts=0, enrollmentInvocations=0,
                          retirementAttempts=0, retirementInvocations=0,
                          verifiedRetired=False, privateState=str(self.root), privateStateRemoved=False)
        self.state['name'] = 'e2e-dev-linux-' + self.state['runUUID']
        self.save()
        require(os.environ.get('GOCOVERDIR'), 'Original native capture is required for this fixture')
        self.runtime = PrivateContainerd(artifacts/'dev-cloud-containerd.json')
        self.runtime.start()
        self.state.update(privateRuntimeState=str(self.runtime.root), privateRuntimeStateRemoved=False)
        self.save()
        self.agent = EnrollmentAgent(self.root, agent_binary.resolve(), artifacts/'dev-cloud-agent-processes.json',
                                     self.runtime.socket)
        self.env = {k:os.environ[k] for k in ('PATH', 'GOCOVERDIR')}
        self.env.update(HOME=str(home), WENDY_CONFIG_DIR=str(self.config.parent), WENDY_SECRET_STORE='file',
                        WENDY_ANALYTICS='false', WENDY_NO_UPDATE_CHECK='1', CI='1', WENDY_RUN_NO_CLOUD_FALLBACK='1')
        self.calls = []

    def save(self):
        atomic(self.journal, self.state)

    def config_view(self):
        parent = self.config.parent.lstat()
        require(stat.S_ISDIR(parent.st_mode) and
                (parent.st_dev, parent.st_ino) == self.config_parent_identity
                and parent.st_uid == os.getuid() and stat.S_IMODE(parent.st_mode) == 0o700,
                'CLI config directory changed; refuse redirected access')
        return cli_config(self.config)

    def call(self, args, device=True, success=True):
        cfg = self.config_view()
        require(cfg['auth'] == self.before['auth'] and cfg['currentContext'] == self.before['currentContext'],
                'CLI access credentials or context changed; never refresh a projection')
        enrollment = args[:2] == ['device', 'enroll']
        retirement = args[:2] == ['device', 'unenroll'] and '--check' not in args
        if enrollment:
            require(self.state['enrollmentAttempts'] == 1 and self.state['enrollmentInvocations'] == 0,
                    'Only one normal enrollment dispatch is authorized')
        if retirement:
            require(self.state['retirementAttempts'] >= 1 and self.state['retirementInvocations'] == 0,
                    'Only one normal retirement dispatch; uncertain outcomes require disposition')
        argv = [str(self.cli), '--json'] + (['--device', self.agent.address] if device else []) + args
        child = subprocess.Popen(argv, env=self.env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                 stderr=subprocess.PIPE, text=True, start_new_session=True)
        # A returned PID consumes the one dispatch even if receipt writing fails.
        # Preflight or Popen failure has not dispatched the retirement command.
        if enrollment:
            self.state['enrollmentInvocations'] += 1
        if retirement:
            self.state['retirementInvocations'] += 1
        record = dict(command=args, directDevice=self.agent.address if device else None,
                      pid=child.pid, exit=None, dispatchedAtNs=time.time_ns())
        timed_out, interrupted = False, False
        try:
            self.calls.append(record)
            self.save()
            atomic(self.artifacts/'dev-cloud-cli-calls.json', self.calls)
            stdout, stderr = child.communicate(timeout=COMMAND_SECONDS)
        except subprocess.TimeoutExpired:
            timed_out = True
        except BaseException:
            interrupted = True
        finally:
            # The normal CLI has no browser fallback; still drain its exact group
            # when timeout/interrupt hides an in-flight enrollment or reset.
            if child.poll() is None:
                try:
                    os.killpg(child.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
            stdout, stderr = child.communicate(timeout=DRAIN_SECONDS)
            record.update(exit=child.returncode, timedOut=timed_out, interrupted=interrupted,
                          reapedAtNs=time.time_ns())
            atomic(self.artifacts/'dev-cloud-cli-calls.json', self.calls)
            try:
                os.killpg(child.pid, 0)
            except ProcessLookupError:
                pass
            else:
                raise AssertionError('CLI process group did not drain')
        result = subprocess.CompletedProcess(argv, child.returncode, stdout, stderr)
        if result.returncode or timed_out or interrupted:
            diagnostics = getattr(self, 'diagnostics', [])
            diagnostics.append(dict(command=args, **checked_diagnostics(result, self.before)))
            self.diagnostics = diagnostics
            atomic(self.artifacts/'dev-cloud-cli-diagnostics.json', diagnostics)
        require(not timed_out and not interrupted, 'CLI timed out/interrupted; exact journal retained')
        require('PRIVATE KEY' not in result.stdout+result.stderr, 'Private material in CLI output')
        if success:
            require(result.returncode == 0, 'Normal CLI command failed; original exit retained in calls journal')
        return result

    def roster(self):
        result = self.call(['cloud', 'discover', '--all', '--cloud-grpc', ENDPOINT], device=False)
        require(not result.stderr, 'Cloud roster stderr must be empty')
        return load(result.stdout)

    def spawn(self):
        self.agent.start()
        pid = self.agent.pid
        text = Path(f'/proc/{pid}/stat').read_text(); ticks = int(text[text.rindex(')')+1:].split()[19])
        self.state.setdefault('agentBirths', []).append(dict(pid=pid, startTicks=ticks,
                            startedAtNs=time.time_ns(), binarySHA256=self.agent.binary_hash))
        self.save()

    def reap_agent(self, restarting=False):
        pid = self.agent.pid
        try:
            self.agent.reap(restarting=restarting)
        finally:
            if self.agent.process is None:
                matches = [r for r in self.agent.records if r['pid'] == pid]
                for birth in self.state.get('agentBirths', []):
                    if birth['pid'] == pid:
                        birth.update(reapedAtNs=time.time_ns(), nativeReceiptPresent=len(matches) == 1)
                        if len(matches) == 1:
                            birth.update(exit=matches[0]['exit'], forcedCleanup=matches[0]['forcedCleanup'],
                                         nativeCounters=matches[0]['nativeCounters'])
                self.save()

    def no_operator_in_agent_state(self):
        no_operator_secrets(self.root, self.before['auth'][0])

    def leaf(self):
        return installed_leaf(self.agent.config)

    def receipt(self, phase, response):
        state = self.state
        tool = getattr(self, 'receipt_tool', None)
        if tool is not None:
            # Only command responses and expected public bindings cross this boundary.
            request = dict(tenant=TENANT, endpoint=ENDPOINT, response=response)
            if phase in ('issued', 'roster', 'completed'):
                request['name'] = state['name']
            if phase == 'roster':
                request['deviceId'] = state['deviceId']
            if phase != 'issued':
                request.update(principal=state['principal'], assetId=state['assetId'])
            if phase in ('retired', 'prepare-retirement'):
                request.update(certificateSHA256=state['leaf']['fingerprint'], certificateSerial=state['leaf']['serial'])
            result = subprocess.run([str(tool), '_dev-enrollment-receipt', phase],
                                    input=json.dumps(request), text=True, capture_output=True,
                                    env={'PATH': os.defpath}, timeout=10)
            require(result.returncode == 0 and not result.stderr, 'Unexpected Dev enrollment ' + phase + ' receipt')
            return load(result.stdout)
        # Standalone invocations retain the existing verifier.
        if phase == 'issued':
            identity, device, asset = enrollment_result(response, state['name'])
            return dict(principal=identity, deviceId=device, assetId=asset)
        if phase == 'roster':
            return selected(response, state['name'], state['assetId'], state['deviceId'])
        if phase == 'retired':
            revoked_and_reset(response, state['principal'], state['assetId'], state['leaf'])
        elif phase == 'preflight':
            require(response.get('principal') == state['principal'] and response.get('cloudBindingVerified') is True
                    and all(response.get(k) is False for k in ('revocationAttempted', 'assetDeleted', 'deviceReset')),
                    'Read-only retirement preflight must preserve this enrolled identity')
        else:
            raise AssertionError('Unknown receipt phase')
        return response

    def retire(self):
        if getattr(self, 'receipt_tool', None):
            intent = self.receipt('prepare-retirement', dict(retirementAttempts=self.state['retirementAttempts'],
                                  retirementInvocations=self.state['retirementInvocations'],
                                  leafPrincipal=self.state['leaf']['principal']))
            self.state['retirementAttempts'] = intent['retirementAttempts']
            command = intent['command']
        else:
            require(self.state['retirementInvocations'] == 0 and self.state['retirementAttempts'] < 2 and self.state.get('assetId')
                    and self.state.get('principal') and self.state.get('leaf'), 'Exact issued identity required for retirement')
            self.state['retirementAttempts'] += 1
            command = ['device', 'unenroll', '--asset-id', self.state['assetId'], '--cloud-grpc', ENDPOINT, '--yes']
        self.save()
        result = self.call(command)
        out = self.receipt('retired', load(result.stdout))
        atomic(self.artifacts/'dev-cloud-unenrollment.json', {key:out[key] for key in
               ('cloud', 'principal', 'assetId', 'certificateSHA256', 'certificateSerial',
                'certificateRevoked', 'assetDeleted', 'deviceReset')})
        self.state['signedRetirementVerified'] = True; self.save()
        rows = self.roster()
        require(not any(row.get('id') == self.state['assetId'] or row.get('name') == self.state['name']
                        for row in rows), 'Run-owned asset remains in the actual Cloud roster')
        require(self.agent.process.wait(timeout=15) == 0, 'Reset did not exit the same disposable Agent normally')
        self.reap_agent(restarting=True)
        for name in ENROLLMENT_KEYS:
            require(not (self.agent.config/name).exists(), 'Reset retained enrollment key/input material')
        persisted = load((self.agent.config/'provisioning.json').read_bytes())
        require(persisted.get('enrolled') is False and not any(persisted.get(k) for k in
                ('certPem', 'chainPem', 'keyPem', 'principalURI', 'acmeDirectoryURL', 'cloudHost')),
                'Reset retained issued credentials or identity')
        self.spawn()
        access = load(self.call(['device', 'access']).stdout)
        require(access.get('shape') == 'open', 'Same private Agent state did not restart Open')
        atomic(self.artifacts/'dev-cloud-after-reset.json', dict(shape=access['shape'],
               enrollmentKeysRemoved=True, cloudAssetAbsent=True))
        self.state.update(cloudMayExist=False, verifiedRetired=True); self.save()

    def exercise(self):
        self.spawn()
        require(load(self.call(['device', 'access']).stdout).get('shape') == 'open', 'Fresh Agent must be Open')
        rows = self.roster()
        require(not any(row.get('name') == self.state['name'] for row in rows), 'Run-owned name already exists')
        previous = {row['id'] for row in rows}
        self.state.update(cloudMayExist=True, enrollmentAttempts=1); self.save()
        enrolled = self.call(['device', 'enroll', '--name', self.state['name'], '--cloud-grpc', ENDPOINT], success=False)
        # Record recoverable reserved IDs even if issuance/reconnect failed. Never delete by name alone.
        recovery = re.findall(r'cloud://' + re.escape(ENDPOINT) + '/tenant/' + TENANT + r'/asset/([0-9a-f-]{36})', enrolled.stderr)
        if len(set(recovery)) == 1:
            self.state['reservedAssetId'] = recovery[0]; self.save()
        require(enrolled.returncode == 0, 'Enrollment failed; exact journal retained, no second enrollment attempted')
        issued = self.receipt('issued', enrolled.stdout)
        identity, device, asset = issued['principal'], issued['deviceId'], issued['assetId']
        require(asset not in previous, 'Enrollment returned a pre-existing Cloud asset')
        self.state.update(principal=identity, deviceId=device, assetId=asset); self.save()
        leaf = self.leaf()
        require(leaf['principal'] == identity, 'CLI result differs from the actual installed device leaf')
        self.state['leaf'] = {k:leaf[k] for k in ('principal', 'fingerprint', 'serial')}; self.save()
        self.no_operator_in_agent_state()
        row = self.receipt('roster', self.roster())
        atomic(self.artifacts/'dev-cloud-roster-row.json', {key:row[key] for key in
               ('id', 'name', 'pkiDeviceName', 'selector')})
        require(load(self.call(['device', 'access']).stdout).get('shape') == 'enrolled', 'Same live Agent must be Enrolled')
        info = load(self.call(['device', 'info', '--read-only']).stdout)
        require(info.get('os') == 'ubuntu' and info.get('cpuArchitecture') == 'arm64', 'Fresh Linux Agent metadata differs')
        checked = load(self.call(['device', 'unenroll', '--check', '--asset-id', asset, '--cloud-grpc', ENDPOINT]).stdout)
        checked = self.receipt('preflight', checked)
        atomic(self.artifacts/'dev-cloud-preflight.json', {key:checked[key] for key in
               ('principal', 'cloudBindingVerified', 'revocationAttempted', 'assetDeleted', 'deviceReset')})
        require(self.leaf()['fingerprint'] == leaf['fingerprint'], 'Read-only check changed the installed certificate')
        self.receipt('roster', self.roster())
        self.retire()
        print(SUCCESS, flush=True)

    def clean(self):
        failures = []
        # One retirement attempt may clean a failed assertion after successful issuance.
        # A failed/uncertain retirement is never automatically repeated.
        if (self.state and self.agent and self.state.get('assetId') and self.state.get('leaf')
                and not self.state['retirementInvocations'] and self.state['retirementAttempts'] < 2):
            try:
                self.retire()
            except BaseException:
                failures.append('signed-retirement-unconfirmed')
        if self.agent:
            try:
                self.reap_agent()
            except BaseException:
                failures.append('agent-reap-or-native-receipt-failed')
        if self.runtime:
            try:
                self.runtime.stop()
            except BaseException:
                failures.append('containerd-inventory-or-drain-failed')
        if self.before:
            try:
                after = self.config_view()
                require(after['auth'] == self.before['auth'] and after['currentContext'] == self.before['currentContext'],
                        'Projected credentials/context changed')
                if self.state:
                    self.state['projectedAuthPreserved'] = True
                if self.agent:
                    self.no_operator_in_agent_state()
                    self.state['noOperatorSecretInAgentState'] = True
            except BaseException:
                failures.append('projected-auth-or-agent-isolation-failed')
        try:
            if self.state and not self.state['cloudMayExist'] and not failures:
                if self.runtime:
                    self.runtime.remove()
                    self.state['privateRuntimeStateRemoved'] = True
                info = self.root.lstat()
                require((info.st_dev, info.st_ino) == self.root_identity and stat.S_ISDIR(info.st_mode), 'Private state identity changed')
                shutil.rmtree(self.root); self.state['privateStateRemoved'] = True
        except BaseException:
            failures.append('private-state-retirement-failed')
        # Independently attempt removal of the scenario's access-only copy,
        # including constructor/retirement/state-cleanup failures.
        try:
            if self.config_parent_identity:
                parent = self.config.parent.lstat()
                require(stat.S_ISDIR(parent.st_mode) and (parent.st_dev, parent.st_ino) == self.config_parent_identity,
                        'Config directory identity changed; no redirected removal')
                self.config.unlink(missing_ok=True)
                if self.state:
                    self.state['limitedConfigRemoved'] = not self.config.exists()
        except BaseException:
            failures.append('limited-config-removal-failed')
        if self.state:
            if self.runtime:
                self.state.update(privateRuntimeState=str(self.runtime.root) if self.runtime.root else None,
                                  allRuntimeProcessesReaped=self.runtime.process is None)
            self.state.update(cleanupFailures=failures, allAgentProcessesReaped=not self.agent or self.agent.process is None)
            self.save()
        require(not failures and (not self.state or (not self.state['cloudMayExist'] and self.state['privateStateRemoved'])),
                'Incomplete retirement/private cleanup; keep exclusive allocation and reconcile the exact journal')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--cli', type=Path, required=True)
    parser.add_argument('--agent', type=Path, required=True)
    parser.add_argument('--artifacts', type=Path, required=True)
    parser.add_argument('--receipt-tool', type=Path)
    args = parser.parse_args()
    os.umask(0o077)
    def interrupted(signum, frame):
        raise InterruptedError('Fixture interrupted; no second enrollment')
    signal.signal(signal.SIGTERM, interrupted)
    journey = Journey.__new__(Journey)
    journey.receipt_tool = args.receipt_tool
    try:
        journey.__init__(args.cli, args.agent, args.artifacts)
        journey.exercise()
    finally:
        journey.clean()
    if journey.receipt_tool:
        journey.receipt('completed', dict(journal=load(journey.journal.read_bytes()),
                        calls=load((journey.artifacts/'dev-cloud-cli-calls.json').read_bytes()),
                        reset=load((journey.artifacts/'dev-cloud-after-reset.json').read_bytes())))


if __name__ == '__main__':
    try:
        if sys.argv[1:2] == ['--observe-private'] and len(sys.argv) == 6:
            private_observation(sys.argv[2], *map(Path, sys.argv[3:]))
        else:
            main()
    except BaseException:
        # Raw service errors may contain credential material. Public artifacts retain
        # stages/actual exits/owned identities; private logs await export privacy checks.
        sys.exit('Disposable Dev enrollment failed; inspect the exact journal and phase receipts. No enrollment retry.')
