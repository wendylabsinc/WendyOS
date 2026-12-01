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
        fixture.agent=Agent()
        return fixture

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
        f.agent=types.SimpleNamespace(address='127.0.0.1:12345')
        f.cli=self.root/'synthetic-program';f.cli.write_text('#!/usr/bin/env python3\nimport sys\nprint("{}")\nsys.exit(7)\n');f.cli.chmod(0o700)
        f.env={'PATH':'/usr/bin:/bin'}
        return f

    def test_original_cli_exit_pid_and_reap_receipt_preserved(self):
        f=self.command_fixture()
        with self.assertRaises(AssertionError):f.call(['device','access'])
        row=json.loads((self.root/'dev-cloud-cli-calls.json').read_text())[0]
        self.assertEqual(row['exit'],7);self.assertGreater(row['pid'],1)
        self.assertGreaterEqual(row['reapedAtNs'],row['dispatchedAtNs'])

    def test_second_enrollment_dispatch_refused_before_process(self):
        f=self.command_fixture();f.state['enrollmentInvocations']=1
        with self.assertRaises(AssertionError):f.call(['device','enroll'])
        self.assertFalse((self.root/'dev-cloud-cli-calls.json').exists())


if __name__ == '__main__': unittest.main(verbosity=2)
