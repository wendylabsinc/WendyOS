"""Offline controls only; no product CLI, Agent, Cloud or real credentials."""
import copy
import datetime as dt
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import types
import unittest
import subprocess
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('dev_enrollment', Path(__file__).with_name('journey.py'))
j = importlib.util.module_from_spec(spec); spec.loader.exec_module(j)
DEVICE = '11111111-1111-4111-8111-111111111111'
ASSET = '22222222-2222-4222-8222-222222222222'
OTHER = '33333333-3333-4333-8333-333333333333'
IDENTITY = f'spiffe://wendy.sh/tenant/{j.TENANT}/device/{DEVICE}'
OPERATOR = f'spiffe://wendy.sh/tenant/{j.TENANT}/operator/synthetic'
LEAF = dict(principal=IDENTITY, fingerprint='a'*64, serial='1234')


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
        self.path=self.root/'config.json'
        self.leaf=dict(principal=OPERATOR,expires=dt.datetime.now(dt.timezone.utc)+dt.timedelta(days=1))
        self.row=dict(id=ASSET,name='e2e-synthetic',pkiDeviceName=DEVICE,
                      selector=f'cloud://{j.ENDPOINT}/tenant/{j.TENANT}/asset/{ASSET}')
        self.retired=dict(cloud=j.ENDPOINT,principal=IDENTITY,assetId=ASSET,
                          certificateSHA256=LEAF['fingerprint'],certificateSerial=LEAF['serial'],
                          certificateRevoked=True,assetDeleted=True,deviceReset=True)

    def tearDown(self): self.tmp.cleanup()

    def config(self, initial=True):
        self.path.write_text(json.dumps(self.cfg));self.path.chmod(0o600)
        with patch.object(j,'certificate',lambda unused:self.leaf):
            return j.cli_config(self.path,initial=initial)

    def test_exact_fresh_projection(self):
        self.assertEqual(self.config(),self.cfg)

    def test_no_refresh_registry_or_references(self):
        for field,value in [('refreshToken','synthetic'),('oauthRefreshTokenRef','synthetic'),
                            ('registryPrivateKey','synthetic'),('registryKeyId','synthetic'),
                            ('apiKey','keychain:synthetic'),('dpopPrivateKey','secret-store:synthetic')]:
            with self.subTest(field=field):
                cfg=copy.deepcopy(self.cfg);self.cfg['auth'][0][field]=value
                with self.assertRaises((AssertionError,ValueError)):self.config()
                self.cfg=cfg

    def test_typed_nested_and_unexpected_values_refused(self):
        for mutate in [lambda c:c['auth'][0].update(apiKey={'nested':'synthetic'}),
                       lambda c:c['auth'][0]['certificates'][0].update(userId={'nested':'synthetic'}),
                       lambda c:c['auth'][0]['certificates'][0].update(organizationId=True),
                       lambda c:c.update(analytics={'enabled':0}),
                       lambda c:c['auth'][0].update(unexpected='synthetic')]:
            original=copy.deepcopy(self.cfg);mutate(self.cfg)
            with self.assertRaises(AssertionError):self.config()
            self.cfg=original

    def test_preexisting_target_binding_refused(self):
        self.cfg['devicePins']['unrelated']={}
        with self.assertRaises(AssertionError):self.config()

    def test_wrong_tenant_or_operator_san_refused(self):
        self.leaf['principal']=OPERATOR.replace('/synthetic','/other')
        with self.assertRaises(AssertionError):self.config()

    def test_near_access_or_certificate_refused(self):
        expiry=self.cfg['auth'][0]['oauthExpiresAt']
        self.cfg['auth'][0]['oauthExpiresAt']=dt.datetime.now(dt.timezone.utc).isoformat()
        with self.assertRaises(AssertionError):self.config()
        self.cfg['auth'][0]['oauthExpiresAt']=expiry
        self.leaf['expires']=dt.datetime.now(dt.timezone.utc)+dt.timedelta(minutes=35)
        with self.assertRaises(AssertionError):self.config()

    def test_duplicate_json_refused(self):
        with self.assertRaises(AssertionError):j.load('{"auth":[],"auth":[]}')

    def test_exact_enrollment_result(self):
        output=f'Enrolling e2e-synthetic with PKI...\nDevice enrolled (name: e2e-synthetic, identity: {IDENTITY}, asset: {ASSET}).\n'
        self.assertEqual(j.enrollment_result(output,'e2e-synthetic'),(IDENTITY,DEVICE,ASSET))

    def test_wrong_or_duplicated_enrollment_result_refused(self):
        out=f'Device enrolled (name: e2e-synthetic, identity: {IDENTITY}, asset: {ASSET}).\n'
        for text in [out+out,out.replace('e2e-synthetic','other'),out.replace('/device/','/operator/')]:
            with self.assertRaises(AssertionError):j.enrollment_result(text,'e2e-synthetic')

    def test_exact_cloud_asset_binding(self):
        self.assertEqual(j.selected([self.row],'e2e-synthetic',ASSET,DEVICE),self.row)

    def test_same_tenant_other_device_or_asset_refused(self):
        for field,value in [('pkiDeviceName',OTHER),('id',OTHER),
                            ('selector',self.row['selector'].replace(j.ENDPOINT,'api.wendy.sh:443'))]:
            row=dict(self.row);row[field]=value
            with self.assertRaises(AssertionError):j.selected([row],'e2e-synthetic',ASSET,DEVICE)

    def test_duplicate_owned_roster_row_refused(self):
        with self.assertRaises(AssertionError):j.selected([self.row,self.row],'e2e-synthetic',ASSET,DEVICE)

    def test_zero_uuid_refused(self):
        with self.assertRaises(AssertionError):j.principal(IDENTITY.replace(DEVICE,'00000000-0000-0000-0000-000000000000'),'device')

    def test_exact_retirement_leaf_and_flags(self):
        j.revoked_and_reset(self.retired,IDENTITY,ASSET,LEAF)

    def test_retirement_requires_revocation_not_exit_alone(self):
        for field in ('certificateRevoked','assetDeleted','deviceReset'):
            row=dict(self.retired);row[field]=False
            with self.assertRaises(AssertionError):j.revoked_and_reset(row,IDENTITY,ASSET,LEAF)

    def test_retirement_other_leaf_asset_or_principal_refused(self):
        for field,value in [('certificateSHA256','b'*64),('certificateSerial','9999'),
                            ('assetId',OTHER),('principal',IDENTITY.replace(DEVICE,OTHER))]:
            row=dict(self.retired);row[field]=value
            with self.assertRaises(AssertionError):j.revoked_and_reset(row,IDENTITY,ASSET,LEAF)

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

    def test_complete_private_state_retirement(self):
        f=self.cleanup_fixture();f.clean()
        self.assertFalse(f.config.exists());self.assertFalse(f.root.exists())
        self.assertTrue(json.loads(f.journal.read_text())['privateStateRemoved'])

    def test_incomplete_cloud_retirement_keeps_exact_private_state(self):
        f=self.cleanup_fixture(cloud=True)
        with self.assertRaises(AssertionError):f.clean()
        self.assertFalse(f.config.exists());self.assertTrue(f.root.exists())
        self.assertTrue(json.loads(f.journal.read_text())['cloudMayExist'])

    def test_agent_native_failure_keeps_state_but_removes_operator_copy(self):
        f=self.cleanup_fixture(agent_error=True)
        with self.assertRaises(AssertionError):f.clean()
        self.assertFalse(f.config.exists());self.assertTrue(f.root.exists())

    def test_changed_private_inode_not_removed(self):
        f=self.cleanup_fixture();saved=f.root.with_name('original');f.root.rename(saved);f.root.mkdir()
        with self.assertRaises(AssertionError):f.clean()
        self.assertTrue(f.root.exists());self.assertTrue(saved.exists());self.assertFalse(f.config.exists())

    def test_bash_runner_requires_limited_fixture_for_new_optin(self):
        text=(j.REPO/'swift/Scripts/E2ETest.sh').read_text()
        block=text[text.index('LIMITED_AUTH=false'):text.index('\nCLI_USER=')]
        start=text.index('resolve_cli_auth_config_path() {')
        function=text[start:text.index('\n}\n',start)+3]
        code=block+'\n'+function+'\nCLI_AUTH_CONFIG_PATH=\nCLI_ADDRESS=\nresolve_cli_auth_config_path\n'
        result=subprocess.run(['/bin/bash','-c',code],env={'PATH':'/usr/bin:/bin',
                              'HOME':str(self.root),'WENDY_E2E_DEV_ENROLLMENT':'true'},capture_output=True,text=True)
        self.assertNotEqual(result.returncode,0);self.assertEqual(result.stdout,'')
        self.assertIn('explicit limited --cli-auth-config',result.stderr)

    def test_constructor_rejection_removes_only_scenario_copy(self):
        home=self.root.resolve()/'home';(home/'.wendy').mkdir(parents=True,mode=0o700);(home/'work').mkdir()
        config=home/'.wendy/config.json';config.write_text('{"auth":[]}');config.chmod(0o600)
        f=j.Journey.__new__(j.Journey)
        previous=Path.cwd()
        try:
            os.chdir(home/'work')
            with patch.dict(os.environ,{'HOME':str(home),'WENDY_E2E_DEV_ENROLLMENT':'true'}),\
                 patch.object(j.platform,'system',lambda:'Linux'),\
                 patch.object(j.platform,'machine',lambda:'aarch64'),\
                 patch.object(j.platform,'node',lambda:'lima-e2e-coverage-runtime'):
                with self.assertRaisesRegex(AssertionError,'Unexpected limited CLI config'):f.__init__(Path('/unused-cli'),Path('/unused-agent'),self.root)
                f.clean()
        finally:os.chdir(previous)
        self.assertFalse(config.exists());self.assertIsNone(f.agent)

    def test_missing_runtime_prevents_any_agent_or_cli_dispatch(self):
        home=self.root.resolve()/'home';(home/'.wendy').mkdir(parents=True,mode=0o700);(home/'work').mkdir()
        config=home/'.wendy/config.json';config.write_text(json.dumps(self.cfg));config.chmod(0o600)
        f=j.Journey.__new__(j.Journey);previous=Path.cwd()
        try:
            os.chdir(home/'work')
            with patch.dict(os.environ,{'HOME':str(home),'WENDY_E2E_DEV_ENROLLMENT':'true','GOCOVERDIR':'/synthetic-unused-native'}),\
                 patch.object(j.platform,'system',lambda:'Linux'),patch.object(j.platform,'machine',lambda:'aarch64'),\
                 patch.object(j.platform,'node',lambda:'lima-e2e-coverage-runtime'),\
                 patch.object(j,'certificate',lambda unused:self.leaf),patch.object(j.shutil,'which',lambda unused:None),\
                 patch.object(j.subprocess,'Popen') as dispatch:
                with self.assertRaisesRegex(AssertionError,'requires genuine containerd'):f.__init__(Path('/unused-cli'),Path('/unused-agent'),self.root)
                f.clean();dispatch.assert_not_called()
        finally:os.chdir(previous)
        self.assertEqual(f.state['enrollmentInvocations'],0);self.assertFalse(config.exists())
        self.assertFalse(f.root.exists());self.assertIsNone(f.agent)

    def test_runtime_cleanup_failure_preserves_state_and_removes_operator_copy(self):
        f=self.cleanup_fixture();runtime=self.root/'runtime';runtime.mkdir()
        def refuse():raise AssertionError('synthetic runtime inventory failure')
        f.runtime=types.SimpleNamespace(root=runtime,process=None,stop=refuse)
        with self.assertRaises(AssertionError):f.clean()
        self.assertFalse(f.config.exists());self.assertTrue(f.root.exists());self.assertTrue(runtime.exists())
        self.assertIn('containerd-inventory-or-drain-failed',json.loads(f.journal.read_text())['cleanupFailures'])

    def test_operator_secret_in_agent_state_refused(self):
        f=j.Journey.__new__(j.Journey);f.root=self.root/'agent';f.root.mkdir();f.before=self.cfg
        (f.root/'leak').write_text(self.cfg['auth'][0]['apiKey'])
        with self.assertRaises(AssertionError):f.no_operator_in_agent_state()

    def test_public_peer_leaf_is_not_operator_secret_material(self):
        f=j.Journey.__new__(j.Journey);f.root=self.root/'agent';f.root.mkdir();f.before=self.cfg
        (f.root/'public').write_text(self.cfg['auth'][0]['certificates'][0]['pemCertificate'])
        f.no_operator_in_agent_state()

    def command_fixture(self):
        f=j.Journey.__new__(j.Journey);f.artifacts=self.root;f.journal=self.root/'journal.json'
        f.before=self.cfg;f.config_view=lambda:self.cfg;f.calls=[]
        f.state=dict(enrollmentAttempts=1,enrollmentInvocations=0,retirementAttempts=0,retirementInvocations=0)
        f.agent=types.SimpleNamespace(address='127.0.0.1:12345');f.runtime=None
        f.cli=self.root/'synthetic-program';f.cli.write_text('#!/usr/bin/env python3\nimport sys\nprint("{}")\nsys.exit(7)\n');f.cli.chmod(0o700)
        f.env={'PATH':'/usr/bin:/bin'}
        return f

    def test_original_cli_exit_pid_and_reap_receipt_preserved(self):
        f=self.command_fixture()
        with self.assertRaises(AssertionError):f.call(['device','access'])
        row=json.loads((self.root/'dev-cloud-cli-calls.json').read_text())[0]
        self.assertEqual(row['exit'],7);self.assertGreater(row['pid'],1)
        self.assertGreaterEqual(row['reapedAtNs'],row['dispatchedAtNs'])

    def test_nonzero_cli_retains_checked_diagnostic_before_asserting(self):
        f=self.command_fixture()
        message='checking provisioning status: reset resource cleanup incomplete; listing containers'
        f.cli.write_text('#!/usr/bin/env python3\nimport sys\nprint('+repr(message)+',file=sys.stderr)\nsys.exit(9)\n')
        with self.assertRaises(AssertionError):f.call(['device','unenroll','--check'])
        row,=json.loads((self.root/'dev-cloud-cli-diagnostics.json').read_text())
        self.assertEqual(row['exit'],9);self.assertEqual(row['stderr'],message+'\n')
        self.assertFalse(row['withheldForPrivacy'])

    def test_diagnostics_withhold_credentials_pem_and_compact_grants(self):
        for value in [self.cfg['auth'][0]['apiKey'], self.cfg['auth'][0]['dpopPrivateKey'],
                      '-----BEGIN CERTIFICATE-----\nsynthetic\n-----END CERTIFICATE-----',
                      'eyJabcdefghijk.abcdefghijk.abcdefghijk']:
            with self.subTest(valueType='synthetic-secret'):
                result=subprocess.CompletedProcess([],1,'',value)
                row=j.checked_diagnostics(result,self.cfg)
                self.assertTrue(row['withheldForPrivacy'])
                self.assertNotIn('stderr',row);self.assertNotIn('stdout',row)
                self.assertNotIn(value,json.dumps(row))

    def test_diagnostics_scan_tail_before_retaining_bounded_prefix(self):
        result=subprocess.CompletedProcess([],1,'','x'*20000+self.cfg['auth'][0]['apiKey'])
        self.assertTrue(j.checked_diagnostics(result,self.cfg)['withheldForPrivacy'])
        result.stderr='ordinary failure '*2000
        row=j.checked_diagnostics(result,self.cfg)
        self.assertEqual(len(row['stderr'].encode()),8192);self.assertTrue(row['stderrTruncated'])

    def test_diagnostics_withhold_secret_split_across_output_streams(self):
        value=self.cfg['auth'][0]['apiKey']
        result=subprocess.CompletedProcess([],1,value[:8],value[8:])
        self.assertTrue(j.checked_diagnostics(result,self.cfg)['withheldForPrivacy'])

    def test_nonzero_process_cannot_persist_projected_access(self):
        f=self.command_fixture();secret=self.cfg['auth'][0]['apiKey']
        f.cli.write_text('#!/usr/bin/env python3\nimport sys\nprint('+repr(secret)+',file=sys.stderr)\nsys.exit(7)\n')
        with self.assertRaises(AssertionError):f.call(['device','access'])
        text=(self.root/'dev-cloud-cli-diagnostics.json').read_text()
        row,=json.loads(text);self.assertTrue(row['withheldForPrivacy']);self.assertNotIn(secret,text)
        self.assertNotIn('stderr',row);self.assertEqual(row['exit'],7)

    def test_diagnostic_write_failure_does_not_repeat_actual_retirement(self):
        with patch.object(j,'certificate',lambda unused:self.leaf):
            f,log=self.retirement_fixture(exit_status=7)
            original=j.atomic
            def refuse_diagnostic(path,value):
                if path.name=='dev-cloud-cli-diagnostics.json':raise OSError('synthetic diagnostic write failure')
                original(path,value)
            with patch.object(j,'atomic',refuse_diagnostic):
                with self.assertRaises(OSError):f.retire()
            with self.assertRaises(AssertionError):f.clean()
        self.assertEqual(log.read_text().splitlines(),['retire'])
        self.assertEqual(f.calls[0]['exit'],7);self.assertEqual(f.state['retirementInvocations'],1)

    def test_second_enrollment_dispatch_refused_before_process(self):
        f=self.command_fixture();f.state['enrollmentInvocations']=1
        with self.assertRaises(AssertionError):f.call(['device','enroll'])
        self.assertFalse((self.root/'dev-cloud-cli-calls.json').exists())

    def retirement_fixture(self, exit_status=0):
        self.config()
        f=self.command_fixture();f.config=self.path
        parent=self.path.parent.stat();f.config_parent_identity=(parent.st_dev,parent.st_ino)
        f.config_view=lambda:j.cli_config(self.path)
        f.root=self.root/'private-agent';f.root.mkdir()
        f.root_identity=(f.root.stat().st_dev,f.root.stat().st_ino)
        config=f.root/'config';config.mkdir();(config/'provisioning.json').write_text('{"enrolled":false}')
        f.agent.config=config;f.agent.process=types.SimpleNamespace(wait=lambda timeout:0)
        f.state.update(assetId=ASSET,principal=IDENTITY,leaf=LEAF,cloudMayExist=True,
                       verifiedRetired=False,privateStateRemoved=False)
        f.roster=lambda:[]
        f.reap_agent=lambda restarting=False:setattr(f.agent,'process',None)
        f.spawn=lambda:None
        log=self.root/'actual-dispatches'
        f.cli.write_text('#!/usr/bin/env python3\nimport sys,json,pathlib\n'
            'retirement="unenroll" in sys.argv\n'
            'with pathlib.Path('+repr(str(log))+').open("a") as s:s.write("retire\\n" if retirement else "observe\\n")\n'
            'print(json.dumps('+repr(self.retired)+' if retirement else {"shape":"open"}))\n'
            'sys.exit('+repr(exit_status)+' if retirement else 0)\n')
        return f,log

    def test_initial2160_advance61_still_dispatches_one_retirement(self):
        real=dt.datetime;start=real.now(dt.timezone.utc)
        class Clock(real):
            current=start
            @classmethod
            def now(cls,tz=None):return cls.current
        self.cfg['auth'][0]['oauthExpiresAt']=(start+dt.timedelta(seconds=2160)).isoformat()
        self.leaf['expires']=start+dt.timedelta(hours=2)
        with patch.object(j.dt,'datetime',Clock),patch.object(j,'certificate',lambda unused:self.leaf):
            f,log=self.retirement_fixture()
            Clock.current=start+dt.timedelta(seconds=61)
            f.retire()
        self.assertEqual(f.state['retirementInvocations'],1)
        self.assertEqual(f.state['retirementAttempts'],1)
        self.assertTrue(f.state['verifiedRetired'])
        self.assertEqual(log.read_text().splitlines().count('retire'),1)
        self.assertTrue(all(row['pid']>1 for row in f.calls))

    def test_followup_margin_preserves_renewal_plus_command_drain(self):
        real=dt.datetime;start=real.now(dt.timezone.utc)
        class Clock(real):
            @classmethod
            def now(cls,tz=None):return start
        self.cfg['auth'][0]['oauthExpiresAt']=(start+dt.timedelta(hours=2)).isoformat()
        self.leaf['expires']=start+dt.timedelta(seconds=1025)
        with patch.object(j.dt,'datetime',Clock):
            with self.assertRaises(AssertionError):self.config(initial=False)
            self.leaf['expires']=start+dt.timedelta(seconds=1026)
            self.config(initial=False)
            with self.assertRaises(AssertionError):self.config(initial=True)
        text=(j.REPO/'go/internal/cli/commands/certrenew.go').read_text()
        self.assertIn('renewLeadTime = 15 * time.Minute',text)
        text=(j.REPO/'go/internal/cli/commands/auth_oidc_login.go').read_text()
        self.assertIn('oauthAccessTokenFreshFor(auth, 90*time.Second)',text)

    def test_local_refusal_keeps_one_actual_cleanup_dispatch_available(self):
        with patch.object(j,'certificate',lambda unused:self.leaf):
            f,log=self.retirement_fixture(exit_status=7)
            original=f.config_view;calls=0
            def transient_local_refusal():
                nonlocal calls
                calls+=1
                if calls==1:raise AssertionError('synthetic pre-dispatch local refusal')
                return original()
            f.config_view=transient_local_refusal
            with self.assertRaises(AssertionError):f.retire()
            self.assertEqual(f.state['retirementInvocations'],0);self.assertFalse(log.exists())
            with self.assertRaises(AssertionError):f.clean()
        self.assertEqual(f.state['retirementAttempts'],2)
        self.assertEqual(f.state['retirementInvocations'],1)
        self.assertEqual(log.read_text().splitlines(),['retire'])
        self.assertEqual(f.calls[0]['exit'],7)
        self.assertFalse(f.config.exists())

    def test_actual_retirement_dispatch_is_never_repeated_by_cleanup(self):
        with patch.object(j,'certificate',lambda unused:self.leaf):
            f,log=self.retirement_fixture(exit_status=7)
            with self.assertRaises(AssertionError):f.retire()
            with self.assertRaises(AssertionError):f.clean()
        self.assertEqual(f.state['retirementAttempts'],1)
        self.assertEqual(f.state['retirementInvocations'],1)
        self.assertEqual(log.read_text().splitlines(),['retire'])

    def test_popen_local_failure_leaves_cleanup_dispatch_available(self):
        with patch.object(j,'certificate',lambda unused:self.leaf):
            f,log=self.retirement_fixture(exit_status=7)
            executable=f.cli;f.cli=self.root/'missing-local-program'
            with self.assertRaises(FileNotFoundError):f.retire()
            self.assertEqual(f.state['retirementInvocations'],0)
            f.cli=executable
            with self.assertRaises(AssertionError):f.clean()
        self.assertEqual(f.state['retirementInvocations'],1)
        self.assertEqual(log.read_text().splitlines(),['retire'])

    def test_post_dispatch_receipt_failure_never_repeats_retirement(self):
        with patch.object(j,'certificate',lambda unused:self.leaf):
            f,log=self.retirement_fixture(exit_status=7)
            original=f.save;saves=0
            def failing_receipt():
                nonlocal saves
                saves+=1
                if saves==2:raise OSError('synthetic receipt-write failure after returned PID')
                original()
            f.save=failing_receipt
            with self.assertRaises(AssertionError):f.retire()
            self.assertEqual(f.state['retirementInvocations'],1)
            self.assertEqual(len(f.calls),1);self.assertGreater(f.calls[0]['pid'],1)
            with self.assertRaises(AssertionError):f.clean()
        self.assertEqual(f.state['retirementInvocations'],1);self.assertEqual(len(f.calls),1)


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

    def test_missing_runtime_refuses_without_process_or_enrollment(self):
        with patch.object(j.shutil,'which',lambda name:None):
            with self.assertRaisesRegex(AssertionError,'requires genuine containerd'):self.runtime.start()
        self.assertIsNone(self.runtime.process);self.assertIsNone(self.runtime.root)
        self.assertEqual(json.loads(self.runtime.receipt.read_text())['missingTools'],['containerd','ctr'])

    def test_long_scenario_home_does_not_become_unix_socket_path(self):
        with patch.dict(os.environ,{'HOME':'/synthetic/'+'x'*300}):self.runtime.start()
        self.assertLess(len(os.fsencode(self.runtime.socket)),100)
        self.assertNotIn('synthetic',str(self.runtime.socket))

    def test_runtime_environment_contains_no_cli_auth_or_native_capture(self):
        with patch.dict(os.environ,{'WENDY_CONFIG_DIR':'/synthetic/operator','GOCOVERDIR':'/synthetic/native'}):self.runtime.start()
        self.assertEqual(set(self.runtime.env),{'PATH','HOME'})
        self.assertEqual(self.runtime.env['HOME'],str(self.runtime.root/'home'))

    def test_nonempty_inventory_refuses_and_still_stops_daemon(self):
        self.images.touch()
        with self.assertRaisesRegex(AssertionError,'no apps, images'):self.runtime.start()
        with self.assertRaisesRegex(AssertionError,'inventory/drain'):self.runtime.stop()
        self.assertIsNone(self.runtime.process)
        self.assertTrue(json.loads(self.runtime.receipt.read_text())['inspectionFailed'])

    def test_inspection_failure_cannot_prevent_independent_reap(self):
        self.runtime.start();self.fail.touch()
        with self.assertRaises(AssertionError):self.runtime.stop()
        self.assertIsNone(self.runtime.process)
        row=json.loads(self.runtime.receipt.read_text());self.assertEqual(row['exit'],0)
        self.assertTrue(row['inspectionFailed'])

    def test_process_creation_failure_closes_private_logs(self):
        with patch.object(j.subprocess,'Popen',side_effect=OSError('synthetic local exec failure')):
            with self.assertRaises(OSError):self.runtime.start()
        self.runtime.stop();self.assertTrue(all(stream.closed for stream in self.runtime.streams))

    def test_replaced_private_runtime_is_not_removed(self):
        self.runtime.start();self.runtime.stop()
        original=self.runtime.root;held=original.with_name(original.name+'-original');original.rename(held);original.mkdir(mode=0o700)
        try:
            with self.assertRaises(AssertionError):self.runtime.remove()
            self.assertTrue(original.exists());self.assertTrue(held.exists())
        finally:original.rmdir();held.rename(original)


if __name__ == '__main__': unittest.main(verbosity=2)
