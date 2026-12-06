"""Offline controls only; no product CLI, Agent, Cloud or real credentials."""
import datetime as dt
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import types
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('dev_enrollment', Path(__file__).with_name('journey.py'))
j = importlib.util.module_from_spec(spec); spec.loader.exec_module(j)
OPERATOR = f'spiffe://wendy.sh/tenant/{j.TENANT}/operator/synthetic'


class Controls(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='dev-enroll-offline-control-')
        self.root = Path(self.tmp.name)
        key='-----BEGIN PRIVATE KEY-----\nAQ==\n-----END PRIVATE KEY-----'
        self.cfg = dict(auth=[dict(j.ROUTES, name='synthetic',apiKey='synthetic-access',
                    oauthExpiresAt=(dt.datetime.now(dt.timezone.utc)+dt.timedelta(hours=2)).isoformat(),
                    dpopPrivateKey=key,certificates=[dict(principalUri=OPERATOR,
                    organizationId=0,pemCertificate='synthetic-public-leaf',
                    pemCertificateChain='synthetic-public-chain',pemPrivateKey=key)])],
                    currentContext='synthetic',completionPromptDismissed=True,
                    analytics=dict(enabled=False),devicePins={})

    def tearDown(self): self.tmp.cleanup()

    def cleanup_fixture(self, cloud=False, agent_error=False):
        fixture=j.Journey.__new__(j.Journey)
        fixture.root=self.root/'private';fixture.root.mkdir()
        fixture.root_identity=(fixture.root.stat().st_dev,fixture.root.stat().st_ino)
        fixture.config=self.root/'owner/config.json';fixture.config.parent.mkdir(mode=0o700)
        fixture.config.write_text('synthetic-limited-copy')
        parent=fixture.config.parent.stat();fixture.config_parent_identity=(parent.st_dev,parent.st_ino)
        fixture.before=None;fixture.artifacts=self.root;fixture.journal=self.root/'journal.json'
        fixture.state=dict(cloudMayExist=cloud,retirementAttempts=0,retirementInvocations=0,privateStateRemoved=False)
        class Agent:
            process=None
            pid=None
            records=[]
            def reap(self,restarting=False):
                if agent_error:raise AssertionError('synthetic native receipt failure')
        fixture.agent=Agent();fixture.runtime=None
        return fixture

    def test_private_agent_is_reaped_on_cli_failure(self):
        fixture = self.cleanup_fixture()
        cli = self.command_fixture()
        binary = self.root/'controlled-agent'
        binary.write_text("""#!/usr/bin/env python3
import os, signal, socket, sys
from pathlib import Path
def stop(signum, frame):
    native = Path(os.environ['GOCOVERDIR'])
    (native / ('covcounters.synthetic.%d.1' % os.getpid())).touch()
    (native / 'covmeta.synthetic').touch()
    sys.exit(0)
signal.signal(signal.SIGTERM, stop)
with socket.socket() as sock:
    sock.bind(('127.0.0.1', int(os.environ['WENDY_AGENT_PORT'])))
    sock.listen()
    while True:
        connection, address = sock.accept()
        connection.close()
""")
        binary.chmod(0o700)
        native = self.root/'native'
        native.mkdir()
        (self.root/'coverage').mkdir()
        binary_hash = j.hashlib.sha256(binary.read_bytes()).hexdigest()
        source = self.root/'coverage/source.json'
        source.write_text(json.dumps({'binaries': {'wendy-agent': {'sha256': binary_hash}}}))
        receipt = self.root/'agent-receipt.json'
        socket_path = self.root/'owned.sock'
        with patch.dict(os.environ, {'GOCOVERDIR': str(native), 'WENDY_E2E_RUN_DIR': str(self.root),
                                     'WENDY_CONFIG_DIR': '/synthetic/operator'}):
            agent = j.EnrollmentAgent(fixture.root, binary, receipt, socket_path)
        self.assertNotIn('WENDY_CONFIG_DIR', agent.environment)
        self.assertEqual(agent.environment['WENDY_CONTAINERD_ADDR'], str(socket_path))
        self.assertEqual((agent.config/'network-access').read_text(), 'local\n')
        cli.agent = fixture.agent = agent
        try:
            agent.start()
            pid = agent.pid
            with self.assertRaisesRegex(AssertionError, 'Normal CLI command failed'):
                cli.call(['device', 'access'])
        finally:
            fixture.clean()
        self.assertEqual((cli.calls[0]['directDevice'], cli.calls[0]['exit']), (agent.address, 7))
        row, = json.loads(receipt.read_text())
        self.assertEqual((row['pid'], row['launcherPID'], row['exit'], row['forcedCleanup']), (pid, pid, 0, False))
        self.assertEqual(row['binarySHA256'], binary_hash)
        self.assertEqual(row['nativeCounters'], [f'covcounters.synthetic.{pid}.1'])
        self.assertEqual(row['metadataHashes'], ['synthetic'])
        self.assertTrue(all((self.root/log).is_file() for log in row['logs']))
        with self.assertRaises(ProcessLookupError):
            os.kill(pid, 0)
        self.assertFalse(fixture.root.exists())
        self.assertTrue(json.loads(fixture.journal.read_text())['allAgentProcessesReaped'])

    def command_fixture(self):
        f=j.Journey.__new__(j.Journey);f.artifacts=self.root;f.journal=self.root/'journal.json'
        f.before=self.cfg;f.config_view=lambda:self.cfg;f.calls=[]
        f.state=dict(enrollmentAttempts=1,enrollmentInvocations=0,retirementAttempts=0,retirementInvocations=0)
        f.agent=types.SimpleNamespace(address='127.0.0.1:12345');f.runtime=None
        f.cli=self.root/'synthetic-program';f.cli.write_text('#!/usr/bin/env python3\nimport sys\nprint("{}")\nsys.exit(7)\n');f.cli.chmod(0o700)
        f.env={'PATH':'/usr/bin:/bin'}
        return f

class RuntimeControls(unittest.TestCase):
    """Controlled local processes/socket only, never the real container runtime."""
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(prefix='ctr-control-');self.root=Path(self.tmp.name)
        self.daemon=self.root/'controlled-containerd';self.ctr=self.root/'controlled-ctr'
        self.fail=self.root/'fail-inspection';self.images=self.root/'unexpected-image'
        self.daemon.write_text('''#!/usr/bin/env python3
import signal,socket,sys,time
address=sys.argv[sys.argv.index('--address')+1]
s=socket.socket(socket.AF_UNIX);s.bind(address);s.listen()
signal.signal(signal.SIGTERM,lambda unused,frame:sys.exit(0))
while True:time.sleep(.02)
''')
        self.ctr.write_text('''#!/usr/bin/env python3
import pathlib,sys
args=sys.argv[1:];address=pathlib.Path(args[args.index('--address')+1])
if not address.is_socket():sys.exit(1)
if pathlib.Path(FAIL).exists():sys.exit(7)
if 'namespaces' in args:print('fixture')
if 'images' in args and pathlib.Path(IMAGES).exists():print('unexpected-image')
'''.replace('FAIL',repr(str(self.fail))).replace('IMAGES',repr(str(self.images))))
        self.daemon.chmod(0o700);self.ctr.chmod(0o700)
        self.lookup=patch.object(j.shutil,'which',lambda name:str(self.daemon if name=='containerd' else self.ctr));self.lookup.start()
        self.runtime=j.PrivateContainerd(self.root/'runtime.json')

    def tearDown(self):
        try:
            if self.runtime.process is not None:
                try:self.runtime.stop()
                except AssertionError:pass
            if self.runtime.root is not None and self.runtime.root.exists():self.runtime.remove()
        finally:self.lookup.stop();self.tmp.cleanup()

    def test_empty_runtime_socket_and_normal_reap(self):
        self.runtime.start();pid=self.runtime.process.pid
        self.assertLess(len(os.fsencode(self.runtime.socket)),100)
        self.assertEqual(self.runtime.inventory()['fixture']['containers'],0)
        self.runtime.stop();self.assertIsNone(self.runtime.process)
        row=json.loads(self.runtime.receipt.read_text())
        self.assertEqual(row['pid'],pid);self.assertEqual(row['exit'],0)
        self.assertFalse(row['forcedCleanup']);self.assertFalse(row['nativeCapture'])
        self.runtime.remove();self.assertFalse(self.runtime.root.exists())

    def test_process_creation_failure_closes_private_logs(self):
        with patch.object(j.subprocess,'Popen',side_effect=OSError('synthetic local exec failure')):
            with self.assertRaises(OSError):self.runtime.start()
        self.runtime.stop();self.assertTrue(all(stream.closed for stream in self.runtime.streams))

if __name__ == '__main__': unittest.main(verbosity=2)
