"""Credential-free synthetic file/CLI controls; no product CLI or live authority."""
import base64
import copy
import datetime as dt
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
import io
import contextlib
import hashlib
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('paired_dev', Path(__file__).with_name('peer_lifecycle.py'))
p = importlib.util.module_from_spec(spec); spec.loader.exec_module(p)
j = p.j
GEN = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'
BOOT = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'
NEXT = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc'
OTHER_BOOT = 'dddddddd-dddd-4ddd-8ddd-dddddddddddd'
IDS = {'A': '11111111-1111-4111-8111-111111111111', 'B': '22222222-2222-4222-8222-222222222222'}
SHA = 'a' * 64


def tlv(tag, body):
    n = len(body)
    length = bytes([n]) if n < 128 else bytes([128 + (n.bit_length() + 7)//8]) + n.to_bytes((n.bit_length() + 7)//8, 'big')
    return bytes([tag]) + length + body


def public_pem(key):
    # Metadata parser fixture, deliberately not an authentication certificate.
    tbs = tlv(160, tlv(2, b'\x02')) + b''.join(tlv(48, b'') for _ in range(5)) + tlv(48, key)
    der = tlv(48, tlv(48, tbs))
    return '-----BEGIN CERTIFICATE-----\n' + base64.b64encode(der).decode() + '\n-----END CERTIFICATE-----'


class Controls(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='paired-dev-offline-')
        self.root = Path(self.tmp.name).resolve(); self.home = self.root/'home'
        (self.home/'.wendy').mkdir(parents=True, mode=0o700); (self.home/'work').mkdir()
        self.artifacts = self.root/'artifacts'; self.artifacts.mkdir()
        key = '-----BEGIN PRIVATE KEY-----\nAQ==\n-----END PRIVATE KEY-----'
        self.cfg = dict(auth=[dict(j.ROUTES, name='synthetic', apiKey='synthetic-access',
            oauthExpiresAt=(dt.datetime.now(dt.timezone.utc)+dt.timedelta(hours=2)).isoformat(),
            dpopPrivateKey=key, certificates=[dict(principalUri=f'spiffe://wendy.sh/tenant/{j.TENANT}/operator/synthetic',
            organizationId=0, pemCertificate='synthetic-operator', pemCertificateChain='synthetic-chain', pemPrivateKey=key)])],
            currentContext='synthetic', completionPromptDismissed=True, analytics=dict(enabled=False), devicePins={})
        self.config = self.home/'.wendy/config.json'; self.config.write_text(json.dumps(self.cfg)); self.config.chmod(0o600)
        self.paths = {}; self.rows = {}
        for i, role in enumerate(('A', 'B')):
            path = self.root/(role+'.json'); self.paths[role] = path
            row = dict(role=role, generation=GEN, bootId=BOOT if role=='A' else OTHER_BOOT, agentPID=100+i, startTicks=500+i,
                       binarySHA256=SHA, address=p.ADDRESSES[role], enrolled=False,
                       principal='', pemCertificate='', enrollmentKeysPresent=[])
            self.rows[role] = row; self.write(role, row)
        self.patch = patch.object(j, 'certificate', self.certificate); self.patch.start()
        self.log = self.root/'argv.jsonl'; self.roster = self.root/'roster.json'; self.roster.write_text('[]')
        self.failure_path = self.root/'fail'; self.program = self.root/'synthetic-cli'
        settings = dict(paths={r:str(v) for r,v in self.paths.items()}, ids=IDS, endpoint=j.ENDPOINT, tenant=j.TENANT,
                        log=str(self.log), roster=str(self.roster), fail=str(self.failure_path),
                        pems={r:public_pem(r.encode()) for r in IDS})
        self.program.write_text('''#!/usr/bin/env python3
import json,pathlib,sys
s=SETTINGS
a=sys.argv[1:]
with open(s['log'],'a') as f:f.write(json.dumps(a)+'\\n')
roster=pathlib.Path(s['roster']); rows=json.loads(roster.read_text())
if 'discover' in a:
 if pathlib.Path(s['fail']).exists() and pathlib.Path(s['fail']).read_text()=='roster':sys.exit(9)
 print(json.dumps(rows));sys.exit(0)
address=a[a.index('--device')+1];role=next(r for r in s['ids'] if address=='192.168.77.'+('2' if r=='A' else '3')+':50051')
path=pathlib.Path(s['paths'][role]);state=json.loads(path.read_text());ident='spiffe://wendy.sh/tenant/'+s['tenant']+'/device/'+s['ids'][role]
if 'enroll' in a:
 name=a[a.index('--name')+1]
 if pathlib.Path(s['fail']).exists() and pathlib.Path(s['fail']).read_text()=='enroll-'+role:sys.exit(8)
 state.update(enrolled=True,principal=ident,pemCertificate=s['pems'][role],enrollmentKeysPresent=['device-key.pem'])
 rows.append(dict(id=s['ids'][role],name=name,pkiDeviceName=s['ids'][role],selector='cloud://'+s['endpoint']+'/tenant/'+s['tenant']+'/asset/'+s['ids'][role]))
 print('Device enrolled (name: '+name+', identity: '+ident+', asset: '+s['ids'][role]+').')
elif 'unenroll' in a:
 if '--check' in a:
  print(json.dumps(dict(principal=ident,cloudBindingVerified=True,revocationAttempted=False,assetDeleted=False,deviceReset=False)));sys.exit(0)
 if pathlib.Path(s['fail']).exists() and pathlib.Path(s['fail']).read_text()=='retire-'+role:print('synthetic refused',file=sys.stderr);sys.exit(7)
 print(json.dumps(dict(cloud=s['endpoint'],principal=ident,assetId=s['ids'][role],certificateSHA256=('a' if role=='A' else 'b')*64,certificateSerial=role,certificateRevoked=True,assetDeleted=True,deviceReset=True)))
 rows=[r for r in rows if r['id']!=s['ids'][role]]
 state.update(enrolled=False,principal='',pemCertificate='',enrollmentKeysPresent=[],agentPID=state['agentPID']+10,startTicks=state['startTicks']+10)
else:print(json.dumps(dict(shape='enrolled' if state['enrolled'] else 'open')))
path.write_text(json.dumps(state));roster.write_text(json.dumps(rows))
'''.replace('SETTINGS', repr(settings)))
        self.program.chmod(0o700)
        self.old = Path.cwd(); os.chdir(self.home/'work')
        self.env = patch.dict(os.environ, HOME=str(self.home), WENDY_E2E_DEV_PEERS='true', GOCOVERDIR=str(self.root/'native'))
        self.env.start()
        self.platform = [patch.object(j.platform, k, lambda v=v:v) for k,v in
                         [('system','Linux'),('machine','aarch64'),('node','lima-e2e-coverage-runtime')]]
        for patcher in self.platform:patcher.start()
        self.fixture = None
        self.owners = self.root/'qemu.json'
        self.owner_rows = {r:dict(qmp=dict(name='mesh-'+r),pid=200+i,startTicks=str(1000+i),disks={'disk.raw':[10,100+i*2], 'vars.fd':[10,101+i*2]}) for i,r in enumerate(('A','B'))}
        self.owners.write_text(json.dumps(self.owner_rows));self.owners.chmod(0o600)

    def tearDown(self):
        os.chdir(self.old)
        for patcher in self.platform:patcher.stop()
        self.env.stop(); self.patch.stop(); self.tmp.cleanup()

    def certificate(self, pem):
        role = next((r for r in IDS if pem == public_pem(r.encode())), None)
        identity = f'spiffe://wendy.sh/tenant/{j.TENANT}/device/{IDS[role]}' if role else self.cfg['auth'][0]['certificates'][0]['principalUri']
        return dict(principal=identity, expires=dt.datetime.now(dt.timezone.utc)+dt.timedelta(days=1),
                    fingerprint=('a' if role=='A' else 'b')*64, serial=role or 'operator')

    def write(self, role, row):
        self.paths[role].write_text(json.dumps(row));self.paths[role].chmod(0o600)

    def make_pair(self):
        self.fixture = p.Pair.__new__(p.Pair)
        self.fixture.__init__(self.program, self.artifacts, self.paths, GEN, SHA, self.owners)
        return self.fixture

    def calls(self, verb):
        return [r for r in map(json.loads,self.log.read_text().splitlines()) if verb in r and '--check' not in r]

    def test_two_distinct_real_local_dispatches_and_individual_reset(self):
        f=self.make_pair(); bindings=f.enroll()
        self.assertEqual(len({r['assetId'] for r in bindings.values()}),2)
        f.retire()
        for peer in f.peers.values():peer.verify_open_reset(self.owners)
        f.close()
        self.assertEqual(len(self.calls('enroll')),2);self.assertEqual(len(self.calls('unenroll')),2)
        self.assertFalse(self.config.exists())
        self.assertTrue(all(peer.state['verifiedRetired'] for peer in f.peers.values()))
        self.assertTrue(all(peer.state['freshStateVerified'] for peer in f.peers.values()))
        closed=json.loads((self.artifacts/'dev-cloud-pair-closed.json').read_text())
        self.assertEqual(closed['unresolvedPeers'],[]);self.assertTrue(closed['guestDisksMayBeRetired'])

    def test_shared_public_key_is_rejected(self):
        f=self.make_pair()
        with patch.object(p,'public_key',lambda unused:b'same-public-key'):
            with self.assertRaisesRegex(AssertionError,'share'):f.enroll()
        f.retire()
        self.assertEqual(len(self.calls('unenroll')),2)

    def test_wrong_role_generation_target_digest_and_types(self):
        for key,value in [('role','B'),('generation',NEXT),('address',p.ADDRESSES['B']),
                          ('binarySHA256','f'*64),('agentPID',True),('startTicks',0),('enrolled',1)]:
            with self.subTest(field=key):
                row=copy.deepcopy(self.rows['A']);row[key]=value;self.write('A',row)
                with self.assertRaises(AssertionError):p.state_file(self.paths['A'],'A',GEN,SHA)

    def test_unknown_or_private_observation_field_rejected(self):
        row=copy.deepcopy(self.rows['A']);row['keyPem']='synthetic-private';self.write('A',row)
        with self.assertRaises(AssertionError):p.state_file(self.paths['A'],'A',GEN,SHA)

    def test_symlink_or_public_mode_observation_rejected(self):
        self.paths['A'].chmod(0o644)
        with self.assertRaises(AssertionError):p.state_file(self.paths['A'],'A',GEN,SHA)
        self.paths['A'].unlink();self.paths['A'].symlink_to(self.paths['B'])
        with self.assertRaises(AssertionError):p.state_file(self.paths['A'],'A',GEN,SHA)

    def test_same_file_cannot_supply_both_peers(self):
        self.paths['B']=self.paths['A']
        with self.assertRaises(AssertionError):self.make_pair()
        self.assertFalse(self.log.exists())

    def test_existing_guest_identity_refused_before_cli(self):
        row=copy.deepcopy(self.rows['A']);row.update(enrolled=True,principal=self.certificate(public_pem(b'A'))['principal'],pemCertificate=public_pem(b'A'))
        self.write('A',row)
        with self.assertRaisesRegex(AssertionError,'Fresh guest'):self.make_pair().enroll()
        self.assertFalse(self.log.exists())
        with self.assertRaises(AssertionError):self.fixture.close()
        self.assertEqual(json.loads((self.artifacts/'dev-cloud-pair-closed.json').read_text())['unresolvedPeers'],['A','B'])

    def test_b_issuance_failure_keeps_a_cleanup_and_unknown_b_journal(self):
        self.failure_path.write_text('enroll-B');f=self.make_pair()
        with self.assertRaises(AssertionError):f.enroll()
        with self.assertRaises(AssertionError):f.retire()
        self.assertTrue(f.peers['A'].state['signedRetirementVerified'])
        self.assertTrue(f.peers['B'].state['cloudMayExist'])
        with self.assertRaises(AssertionError):f.close()
        self.assertFalse(self.config.exists());self.assertEqual(len(self.calls('enroll')),2)
        self.assertEqual(len(self.calls('unenroll')),1)

    def test_a_retirement_failure_does_not_skip_b_or_retry_a(self):
        f=self.make_pair();f.enroll();self.failure_path.write_text('retire-A')
        for _ in range(2):
            with self.assertRaises(AssertionError):f.retire()
        self.assertTrue(f.peers['B'].state['signedRetirementVerified'])
        self.assertEqual(len(self.calls('unenroll')),2)
        self.assertEqual(f.peers['A'].state['retirementInvocations'],1)
        with self.assertRaises(AssertionError):f.close()
        self.assertFalse(self.config.exists())

    def test_repeated_enrollment_is_rejected_without_second_dispatch(self):
        f=self.make_pair();f.enroll()
        with self.assertRaises(AssertionError):f.enroll()
        self.assertEqual(len(self.calls('enroll')),2)

    def test_reset_requires_signed_retirement_and_actual_open_keys_absence(self):
        f=self.make_pair();f.enroll();peer=f.peers['A']
        with self.assertRaises(AssertionError):peer.verify_open_reset(self.owners)
        peer.retire();row=json.loads(self.paths['A'].read_text());row['enrollmentKeysPresent']=['device-key.pem'];self.write('A',row)
        with self.assertRaises(AssertionError):peer.verify_open_reset(self.owners)
        self.assertFalse(peer.state['verifiedRetired'])

    def test_reboot_binds_owner_boot_and_original_leaf(self):
        f=self.make_pair();f.enroll();peer=f.peers['A']
        with self.assertRaises(AssertionError):peer.verify_after_reboot(BOOT,self.owners)
        row=json.loads(self.paths['A'].read_text());row['bootId']=NEXT;self.write('A',row)
        with self.assertRaises(AssertionError):peer.verify_after_reboot(BOOT,self.owners)
        self.assertEqual(peer.verify_after_reboot(NEXT,self.owners)['bootId'],NEXT)
        row.update(principal=self.certificate(public_pem(b'B'))['principal'],pemCertificate=public_pem(b'B'));self.write('A',row)
        with self.assertRaises(AssertionError):peer.verify_after_reboot(NEXT,self.owners)

    def test_expired_copy_prevents_cli_and_close_still_removes_it(self):
        f=self.make_pair();self.cfg['auth'][0]['oauthExpiresAt']=dt.datetime.now(dt.timezone.utc).isoformat();self.config.write_text(json.dumps(self.cfg))
        with self.assertRaises(AssertionError):f.enroll()
        self.assertFalse(self.log.exists())
        with self.assertRaises(AssertionError):f.close()
        self.assertFalse(self.config.exists())

    def test_constructor_refusal_cleanup_preserves_guest_observations(self):
        self.cfg['auth'][0]['refreshToken']='synthetic-not-allowed';self.config.write_text(json.dumps(self.cfg))
        with self.assertRaises(AssertionError):self.make_pair()
        with self.assertRaises(AssertionError):self.fixture.close()
        self.assertFalse(self.config.exists())
        self.assertTrue(all(path.exists() for path in self.paths.values()))

    def test_public_spki_parser_distinct_key_and_malformed_der(self):
        self.assertNotEqual(p.public_key(public_pem(b'A')),p.public_key(public_pem(b'B')))
        for value in [b'',b'\x30\x80',b'\x30\x03\x30\x05',b'\x30\x81\x01\x00']:
            pem='-----BEGIN CERTIFICATE-----\n'+base64.b64encode(value).decode()+'\n-----END CERTIFICATE-----'
            with self.assertRaises((AssertionError,IndexError)):p.public_key(pem)

    def test_initial_shared_disk_or_qemu_refused_before_cli(self):
        self.owner_rows['B']['disks']['disk.raw']=self.owner_rows['A']['disks']['disk.raw']
        self.owners.write_text(json.dumps(self.owner_rows))
        with self.assertRaisesRegex(AssertionError,'Aliased'):self.make_pair()
        self.assertFalse(self.log.exists())
        with self.assertRaises(AssertionError):self.fixture.close()
        self.assertFalse(self.config.exists())

    def test_reboot_and_reset_cannot_substitute_another_disk(self):
        f=self.make_pair();f.enroll();peer=f.peers['A'];peer.retire()
        self.owner_rows['A']['disks']['disk.raw']=[10,999];self.owners.write_text(json.dumps(self.owner_rows))
        with self.assertRaisesRegex(AssertionError,'disk/firmware'):peer.verify_after_reboot(NEXT,self.owners)
        with self.assertRaisesRegex(AssertionError,'disk/firmware'):peer.verify_open_reset(self.owners)
        self.assertFalse(peer.state['verifiedRetired'])

    def test_same_kernel_boot_is_not_two_guests(self):
        row=copy.deepcopy(self.rows['B']);row['bootId']=BOOT;self.write('B',row)
        f=self.make_pair()
        with self.assertRaisesRegex(AssertionError,'Separate guest'):f.enroll()
        self.assertEqual(len(self.calls('enroll')),2)

    def test_roster_failure_after_signed_delete_reconciles_read_only(self):
        f=self.make_pair();f.enroll();self.failure_path.write_text('roster')
        with self.assertRaises(AssertionError):f.retire()
        self.assertTrue(all(peer.state['signedRetirementVerified'] for peer in f.peers.values()))
        self.failure_path.unlink();f.retire()
        self.assertEqual(len(self.calls('unenroll')),2)
        self.assertTrue(all(peer.state['cloudAssetAbsent'] for peer in f.peers.values()))

    def test_public_key_check_failure_retains_leaf_for_safe_individual_cleanup(self):
        f=self.make_pair()
        with patch.object(p,'public_key',side_effect=AssertionError('synthetic public parser refusal')):
            with self.assertRaises(AssertionError):f.enroll()
        self.assertIn('leaf',f.peers['A'].state);self.assertIn('enrolledAgent',f.peers['A'].state)
        f.retire();f.peers['A'].verify_open_reset(self.owners)
        with self.assertRaises(AssertionError):f.close()
        closed=json.loads((self.artifacts/'dev-cloud-pair-closed.json').read_text())
        self.assertEqual(closed['unresolvedPeers'],['B']);self.assertFalse(closed['guestDisksMayBeRetired'])
        self.assertEqual(len(self.calls('enroll')),1);self.assertEqual(len(self.calls('unenroll')),1)

    def test_unseen_preexisting_b_retained_after_a_parser_failure_and_reset(self):
        row=copy.deepcopy(self.rows['B'])
        row.update(enrolled=True,principal=self.certificate(public_pem(b'B'))['principal'],
                   pemCertificate=public_pem(b'B'),enrollmentKeysPresent=['device-key.pem'])
        self.write('B',row)
        existing=dict(id=IDS['B'],name='pre-existing-B',pkiDeviceName=IDS['B'],
                      selector=f"cloud://{j.ENDPOINT}/tenant/{j.TENANT}/asset/{IDS['B']}")
        self.roster.write_text(json.dumps([existing]));f=self.make_pair()
        with patch.object(p,'public_key',side_effect=AssertionError('synthetic A parser failure')):
            with self.assertRaises(AssertionError):f.enroll()
        f.retire();f.peers['A'].verify_open_reset(self.owners)
        self.assertTrue(f.peers['A'].state['verifiedRetired'])
        with self.assertRaises(AssertionError):f.close()
        closed=json.loads((self.artifacts/'dev-cloud-pair-closed.json').read_text())
        self.assertEqual(closed['unresolvedPeers'],['B']);self.assertFalse(closed['guestDisksMayBeRetired'])
        self.assertEqual(json.loads(self.paths['B'].read_text()),row)
        self.assertEqual(json.loads(self.roster.read_text()),[existing])
        self.assertFalse(self.config.exists())
        self.assertEqual(len(self.calls('enroll')),1);self.assertEqual(len(self.calls('unenroll')),1)

    def test_unseen_invalid_b_observation_does_not_authorize_disk_retirement(self):
        self.paths['B'].write_text('{"invalid":"not a peer observation"}')
        f=self.make_pair()
        with patch.object(p,'public_key',side_effect=AssertionError('synthetic A parser failure')):
            with self.assertRaises(AssertionError):f.enroll()
        f.retire();f.peers['A'].verify_open_reset(self.owners)
        with self.assertRaises(AssertionError):f.close()
        closed=json.loads((self.artifacts/'dev-cloud-pair-closed.json').read_text())
        self.assertEqual(closed['unresolvedPeers'],['B']);self.assertFalse(closed['guestDisksMayBeRetired'])

    def test_open_cli_refusal_cannot_create_positive_fresh_custody(self):
        self.program.write_text(self.program.read_text().replace("shape='enrolled' if state['enrolled'] else 'open'", "shape='enrolled'"))
        f=self.make_pair()
        with self.assertRaisesRegex(AssertionError,'Fresh peer must be Open'):f.enroll()
        self.assertFalse(f.peers['A'].state['freshStateVerified'])
        with self.assertRaises(AssertionError):f.close()
        closed=json.loads((self.artifacts/'dev-cloud-pair-closed.json').read_text())
        self.assertEqual(closed['unresolvedPeers'],['A','B']);self.assertFalse(closed['guestDisksMayBeRetired'])
        self.assertEqual(len(self.calls('enroll')),0)

    def test_constructor_cannot_authorize_retiring_preexisting_journal_state(self):
        (self.artifacts/'A').mkdir()
        (self.artifacts/'A/prior-private-state').write_text('synthetic prior ownership')
        with self.assertRaises(FileExistsError):self.make_pair()
        with self.assertRaises(AssertionError):self.fixture.close()
        row=json.loads((self.artifacts/'dev-cloud-pair-closed.json').read_text())
        self.assertFalse(row['guestDisksMayBeRetired']);self.assertFalse(self.config.exists())
        self.assertTrue((self.artifacts/'A/prior-private-state').exists())


class ObserverControls(unittest.TestCase):
    """Synthetic private guest/proc files, never a real device or authority."""
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(prefix='peer-observer-offline-');self.root=Path(self.tmp.name)
        spec=importlib.util.spec_from_file_location('guest_public_observer',Path(__file__).with_name('peer_state.py'))
        self.o=importlib.util.module_from_spec(spec);spec.loader.exec_module(self.o)
        self.proc=self.root/'proc';self.guest=self.root/'guest'
        self.config=self.guest/GEN/'A'/'agent-config';self.config.mkdir(parents=True,mode=0o700)
        self.config.parent.chmod(0o700)
        pr=self.proc/'100';pr.mkdir(parents=True)
        self.binary=self.root/'synthetic-agent';self.binary.write_bytes(b'controlled public binary bytes')
        (pr/'exe').symlink_to(self.binary)
        (pr/'stat').write_text('100 (synthetic) '+' '.join(['S']+['0']*18+['1000']))
        (pr/'status').write_text('Uid:\t'+'\t'.join([str(os.getuid())]*4)+'\n')
        self.environment={b'WENDY_CONFIG_PATH':os.fsencode(self.config),b'WENDY_AGENT_PORT':b'50051'}
        self.set_env()
        boot=self.proc/'sys/kernel/random/boot_id';boot.parent.mkdir(parents=True);boot.write_text(BOOT)
        self.state=self.config/'provisioning.json';self.state.write_text('{"enrolled":false}');self.state.chmod(0o600)
        self.sha=hashlib.sha256(self.binary.read_bytes()).hexdigest()
        self.patches=[patch.object(self.o,'PROC',self.proc),patch.object(self.o,'GUEST_ROOT',self.guest)]
        for x in self.patches:x.start()

    def tearDown(self):
        for x in self.patches:x.stop()
        self.tmp.cleanup()

    def set_env(self):
        (self.proc/'100/environ').write_bytes(b'\0'.join(k+b'='+v for k,v in self.environment.items())+b'\0')

    def observe(self):return self.o.observe('A',GEN,100,1000,self.sha)

    def test_open_observation_is_exact_typed_public_schema(self):
        row=self.observe();self.assertEqual(set(row),p.STATE_FIELDS);self.assertFalse(row['enrolled'])
        self.assertEqual(row['agentPID'],100);self.assertEqual(row['bootId'],BOOT)

    def test_binary_birth_config_port_and_operator_environment_refused(self):
        with self.assertRaises(AssertionError):self.o.observe('A',GEN,100,1001,self.sha)
        with self.assertRaises(AssertionError):self.o.observe('A',GEN,100,1000,'0'*64)
        for key,value in [(b'WENDY_CONFIG_PATH',b'/unrelated'),(b'WENDY_AGENT_PORT',b'9'),(b'WENDY_API_KEY',b'synthetic-secret')]:
            original=dict(self.environment);self.environment[key]=value;self.set_env()
            with self.assertRaises(AssertionError):self.observe()
            self.environment=original;self.set_env()

    def test_inline_key_or_open_issued_state_refused(self):
        for state in [dict(enrolled=False,keyPem='synthetic-key'),dict(enrolled=False,certPem='synthetic-leaf'),dict(enrolled='false')]:
            self.state.write_text(json.dumps(state))
            with self.assertRaises(AssertionError):self.observe()

    def test_device_private_file_is_never_read(self):
        key=self.config/'device-key.pem';key.write_text('synthetic-device-secret')
        original=Path.read_bytes
        def guarded(path):
            if path==key:raise AssertionError('device key read')
            return original(path)
        with patch.object(Path,'read_bytes',guarded):row=self.observe()
        self.assertEqual(row['enrollmentKeysPresent'],['device-key.pem'])
        self.assertNotIn('synthetic-device-secret',json.dumps(row))

    def test_private_symlink_or_public_state_is_refused(self):
        self.state.chmod(0o644)
        with self.assertRaises(AssertionError):self.observe()
        self.state.unlink();self.state.symlink_to(self.binary)
        with self.assertRaises(AssertionError):self.observe()

    def test_error_output_has_no_exception_values(self):
        stdout,stderr=io.StringIO(),io.StringIO()
        argv=['peer_state.py','--role','A','--generation',GEN,'--agent-pid','100','--start-ticks','1000','--binary-sha256',self.sha]
        with patch.object(self.o.sys,'argv',argv),patch.object(self.o,'observe',side_effect=AssertionError('synthetic-secret-never-print')),\
             contextlib.redirect_stdout(stdout),contextlib.redirect_stderr(stderr):
            self.assertEqual(self.o.main(),1)
        self.assertEqual(stdout.getvalue(),'');self.assertNotIn('synthetic-secret',stderr.getvalue())
        self.assertEqual(json.loads(stderr.getvalue())['failureClass'],'AssertionError')


if __name__ == '__main__':unittest.main(verbosity=2)
