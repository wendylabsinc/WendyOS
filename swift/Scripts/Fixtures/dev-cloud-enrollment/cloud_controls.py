"""Offline metadata/policy/lifecycle controls; never real credentials or Cloud."""
import copy
import errno
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import types
import unittest
from unittest.mock import patch


def module(name, file):
    spec=importlib.util.spec_from_file_location(name,Path(__file__).with_name(file))
    m=importlib.util.module_from_spec(spec);spec.loader.exec_module(m);return m


c=module('cloud_info_controls','cloud_info.py')
p=module('tcp443_controls','tcp443.py')
OBSERVED=json.loads(Path(__file__).with_name('cloud_observations.json').read_text())


class MetadataControls(unittest.TestCase):
    def setUp(self):
        self.row=dict(version='synthetic-current',os='ubuntu',osVersion='24.04',cpuArchitecture='arm64',
                      deviceType='',organization=dict(id=c.j.TENANT))

    def result(self,row):return subprocess.CompletedProcess([],0,json.dumps(row),'')

    def test_complete_metadata_and_legitimate_optional_empty_device_type(self):
        self.assertEqual(c.info(self.result(self.row)),self.row)
        self.assertEqual(c.info(self.result(self.row),self.row),self.row)

    def test_same_tenant_wrong_hardware_version_or_os_rejected(self):
        for field,value in [('version','wrong-version'),('osVersion','wrong-os-version'),('deviceType','jetson-agx-thor'),
                            ('os','linux'),('cpuArchitecture','amd64')]:
            row=copy.deepcopy(self.row);row[field]=value
            with self.subTest(field=field),self.assertRaises(AssertionError):c.info(self.result(row),self.row)

    def test_missing_null_wrong_tenant_or_malformed_fields_rejected(self):
        for org in [None,{},dict(id='other-tenant'),c.j.TENANT]:
            row=copy.deepcopy(self.row);row['organization']=org
            with self.assertRaises(AssertionError):c.info(self.result(row))
        for field in c.FIELDS:
            row=copy.deepcopy(self.row);row.pop(field)
            with self.assertRaises(AssertionError):c.info(self.result(row))

    def test_unknown_asset_error_exact_code_and_no_success_output(self):
        asset='synthetic-missing'
        error=dict(error=dict(code='no_device',exit=4,retryable=False,message='Missing '+asset,next_steps=[]))
        result=subprocess.CompletedProcess([],4,'',json.dumps(error))
        c.missing_asset(result,asset)
        for mutate in [lambda r:setattr(r,'returncode',0),lambda r:setattr(r,'stdout','{}'),
                       lambda r:setattr(r,'stderr',json.dumps(dict(error=dict(code='device_unreachable',exit=4,retryable=False,message=asset)))),
                       lambda r:setattr(r,'stderr',json.dumps(dict(error=dict(code='no_device',exit=4,retryable=False,message='unrelated'))))]:
            r=copy.deepcopy(result);mutate(r)
            with self.assertRaises(AssertionError):c.missing_asset(r,asset)

    def test_presence_requires_actual_structured_registration_and_public_broker(self):
        row=dict(msg='registered presence with cloud relay',level='info',endpoint='synthetic.dev.example:443')
        self.assertEqual(c.presence_record(json.dumps(row).encode())['endpoint'],row['endpoint'])
        self.assertIsNone(c.presence_record(b'failed: registered presence with cloud relay'))
        row['level']='error';self.assertIsNone(c.presence_record(json.dumps(row).encode()))
        row.update(level='info',endpoint='synthetic.dev.example:50052')
        with self.assertRaises(AssertionError):c.presence_record(json.dumps(row).encode())

    def test_real_https_presence_implicit_and_explicit443(self):
        row=copy.deepcopy(OBSERVED['presence'])
        for endpoint in ['https://tunnel.dev.wendy.dev','https://tunnel.dev.wendy.dev:443',
                         'https://tunnel.dev.wendy.dev:443/','tunnel.dev.wendy.dev:443']:
            row['endpoint']=endpoint
            self.assertEqual(c.presence_record(json.dumps(row).encode())['endpoint'],endpoint)

    def test_invalid_plaintext_credentials_paths_and_other_ports_rejected(self):
        row=copy.deepcopy(OBSERVED['presence'])
        for endpoint in ['', 'tunnel.dev.wendy.dev','http://tunnel.dev.wendy.dev:443',
                         'ftp://tunnel.dev.wendy.dev:443','https://tunnel.dev.wendy.dev:50052',
                         'https://tunnel.dev.wendy.dev:80','https://tunnel.dev.wendy.dev:65535',
                         'https://user:pass@tunnel.dev.wendy.dev','https:///missing-host',
                         'https://tunnel.dev.wendy.dev:','https://tunnel.dev.wendy.dev:bad',
                         'https://tunnel.dev.wendy.dev/path','https://tunnel.dev.wendy.dev?',
                         'https://tunnel.dev.wendy.dev#', 'https://tunnel.dev.wendy.dev\n']:
            row['endpoint']=endpoint
            with self.subTest(endpoint=endpoint),self.assertRaises((AssertionError,ValueError)):
                c.presence_record(json.dumps(row).encode())

    def test_historical_relay_absence_is_preserved_exactly_for_swift(self):
        for row in OBSERVED['relayInfo']:
            self.assertEqual(c.organization_result(row,allow_missing=True),
                             dict(organizationPresent=False,organization=None))
            with self.assertRaises(AssertionError):c.organization_result(row)
        row=copy.deepcopy(self.row);row['organization']=None
        self.assertEqual(c.organization_result(row,allow_missing=True),
                         dict(organizationPresent=True,organization=None))
        with self.assertRaises(AssertionError):c.info(self.result(row))
        self.assertIsNone(c.info(self.result(row),self.row,cloud=True)['organization'])

    def test_wrong_nonempty_tenant_and_malformed_cloud_organization_are_ordinary_failures(self):
        for value in [False,'missing',[],{},dict(id=''),dict(id='other-tenant'),dict(id=123),
                      dict(id=c.j.TENANT,name=False),dict(id=c.j.TENANT,unexpected=True)]:
            row=copy.deepcopy(self.row);row['organization']=value
            with self.assertRaises(AssertionError):c.info(self.result(row),self.row,cloud=True)
        self.assertEqual(c.organization_result(self.row,allow_missing=True),
                         dict(organizationPresent=True,organization=self.row['organization']))


class FakeCall:
    def __init__(self,results):self.results=iter(results);self.calls=[]
    def __call__(self,*args):self.calls.append(args);return next(self.results)


class PolicyControls(unittest.TestCase):
    def setUp(self):
        self.syscall=FakeCall([4,77,0,0]);self.prctl=FakeCall([0])
        self.lib=types.SimpleNamespace(syscall=self.syscall,prctl=self.prctl)
        self.patches=[patch.object(p.platform,'system',lambda:'Linux'),patch.object(p.platform,'machine',lambda:'aarch64'),
                      patch.object(p.ctypes,'CDLL',lambda *a,**k:self.lib),patch.object(p.os,'close')]
        for x in self.patches:x.start()

    def tearDown(self):
        for x in reversed(self.patches):x.stop()

    def test_exact_kernel_abi_rules_and_restriction(self):
        self.assertEqual(p.install(),4)
        self.assertEqual([x[0] for x in self.syscall.calls],[444,444,445,446])
        ruleset=self.syscall.calls[1][1]._obj;port=self.syscall.calls[2][3]._obj
        self.assertEqual((ruleset.filesystem,ruleset.network),(0,2))
        self.assertEqual((port.access,port.port),(2,443))
        self.assertEqual(self.prctl.calls,[(38,1,0,0,0)])
        p.os.close.assert_called_once_with(77)

    def test_unsupported_abi_refuses_before_create_or_exec(self):
        for abi in [-1,0,1,2,3]:
            self.syscall.results=iter([abi]);self.syscall.calls=[]
            with self.assertRaises(AssertionError):p.install()
            self.assertEqual(len(self.syscall.calls),1)

    def test_create_rule_prctl_and_restrict_errors_fail_closed(self):
        for values,prctl in [([4,-1],0),([4,77,-1],0),([4,77,0],-1),([4,77,0,-1],0)]:
            self.syscall.results=iter(values);self.prctl.results=iter([prctl])
            with self.assertRaises(AssertionError):p.install()

    def test_wrong_platform_refuses_without_syscall(self):
        with patch.object(p.platform,'system',lambda:'Darwin'):
            with self.assertRaises(AssertionError):p.install()
        self.assertEqual(self.syscall.calls,[])

    def test_probe_accepts_only_actual_policy_denial_after_reachable_control(self):
        class Connected:
            def __enter__(self):return self
            def __exit__(self,*a):pass
            def settimeout(self,*a):pass
            def connect_ex(self,*a):return self.result
        for code in [errno.EACCES,0,errno.ECONNREFUSED,errno.ETIMEDOUT,errno.EHOSTUNREACH,errno.EPERM]:
            sock=Connected();sock.result=code
            with patch.object(p,'install',lambda:4),patch.object(p.socket,'create_connection',lambda *a,**k:Connected()),\
                 patch.object(p.socket,'socket',lambda:sock):
                if code==errno.EACCES:self.assertEqual(p.probe('127.0.0.1:23456')['guardedErrno'],errno.EACCES)
                else:
                    with self.assertRaises(AssertionError):p.probe('127.0.0.1:23456')

    def test_probe_dead_port_fails_before_policy(self):
        with patch.object(p,'install') as install,patch.object(p.socket,'create_connection',side_effect=ConnectionRefusedError):
            with self.assertRaises(ConnectionRefusedError):p.probe('127.0.0.1:23456')
            install.assert_not_called()


class LifecycleControls(unittest.TestCase):
    def test_cloud_read_failure_cleanup_skips_reads_and_retires_once(self):
        f=c.CloudInfoJourney.__new__(c.CloudInfoJourney)
        f.reads_due=False;f.reads_attempted=False
        calls=[]
        def fail():calls.append('read');raise AssertionError('synthetic read refusal')
        f.read_cloud_info=fail
        def original_exercise(self):self.retire()
        def original_retire(self):calls.append('normal-retire')
        with patch.object(c.j.Journey,'exercise',original_exercise),patch.object(c.j.Journey,'retire',original_retire):
            with self.assertRaises(AssertionError):f.exercise()
            self.assertFalse(f.reads_due)
            f.retire()  # the parent's finally-cleanup invokes this same method
        self.assertEqual(calls,['read','normal-retire']);self.assertTrue(f.reads_attempted)

    def test_normal_path_cloud_reads_precede_unchanged_retirement(self):
        f=c.CloudInfoJourney.__new__(c.CloudInfoJourney);f.reads_due=False;f.reads_attempted=False
        calls=[];f.read_cloud_info=lambda:calls.append('read')
        with patch.object(c.j.Journey,'exercise',lambda self:self.retire()),\
             patch.object(c.j.Journey,'retire',lambda self:calls.append('normal-retire')):
            f.exercise()
        self.assertEqual(calls,['read','normal-retire']);self.assertFalse(f.reads_due)

    def test_cloud_call_uses_explicit_selector_without_injected_direct_target(self):
        with tempfile.TemporaryDirectory(prefix='cloud-call-control-') as name:
            root=Path(name);binary=root/'synthetic-cli';binary.write_bytes(b'public controlled binary')
            f=c.CloudInfoJourney.__new__(c.CloudInfoJourney);f.root=root;f.artifacts=root;f.cli=binary;f.cloud_calls=0;f.calls=[]
            selector=f'cloud://{c.j.ENDPOINT}/tenant/{c.j.TENANT}/asset/11111111-1111-4111-8111-111111111111'
            def call(args,device=True,success=True):
                self.assertFalse(device);self.assertEqual(args[-1],selector)
                f.calls.append(dict(pid=123))
                c.j.atomic(root/'dev-cloud-route-1.json',dict(policyInstalled=True,abi=4,pid=123,startTicks=456,allowedTCPPorts=[443],
                    cliSHA256=c.hashlib.sha256(binary.read_bytes()).hexdigest()))
                return subprocess.CompletedProcess([],0,'{}','')
            f.call=call
            f.cloud_call(['device','info','--read-only','--device',selector])
            self.assertEqual(f.cli,binary)
            wrapper=(root/'cloud-cli-1').read_text();self.assertIn(str(binary),wrapper);self.assertIn('exec',wrapper)

    def test_bad_policy_receipt_or_binary_rejected_and_cli_restored(self):
        for change in [dict(policyInstalled=False),dict(allowedTCPPorts=[443,50052]),dict(pid=999),dict(startTicks=0),dict(cliSHA256='wrong')]:
            with tempfile.TemporaryDirectory(prefix='cloud-call-negative-') as name:
                root=Path(name);binary=root/'synthetic-cli';binary.write_bytes(b'public controlled binary')
                f=c.CloudInfoJourney.__new__(c.CloudInfoJourney);f.root=root;f.artifacts=root;f.cli=binary;f.cloud_calls=0;f.calls=[]
                def call(*args,**kwargs):
                    f.calls.append(dict(pid=123))
                    row=dict(policyInstalled=True,abi=4,pid=123,startTicks=456,allowedTCPPorts=[443],cliSHA256=c.hashlib.sha256(binary.read_bytes()).hexdigest());row.update(change)
                    c.j.atomic(root/'dev-cloud-route-1.json',row);return subprocess.CompletedProcess([],0,'{}','')
                f.call=call
                with self.assertRaises(AssertionError):f.cloud_call(['device','info','--read-only'])
                self.assertEqual(f.cli,binary)


if __name__=='__main__':unittest.main(verbosity=2)
