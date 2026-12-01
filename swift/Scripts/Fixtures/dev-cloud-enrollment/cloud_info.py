"""One disposable Dev lifecycle plus real broker-selected read-only Agent info.

Parent issuance, direct calls, credential guards and exact retirement stay intact.
Only the selected Cloud reads run under the TCP443-only child policy.
"""
import argparse
import hashlib
import importlib.util
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
from urllib.parse import urlsplit
import uuid

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location('dev_cloud_info_parent', Path(__file__).with_name('journey.py'))
j = importlib.util.module_from_spec(spec); spec.loader.exec_module(j)
POLICY = Path(__file__).with_name('tcp443.py')
SUCCESS = 'Cloud-selected enrolled info and normal signed retirement verified'
FIELDS = ('version', 'os', 'osVersion', 'cpuArchitecture', 'deviceType')


def organization_result(row, allow_missing=False):
    value = row.get('organization')
    if value is None and allow_missing:
        return dict(organizationPresent='organization' in row, organization=None)
    j.require(type(value) is dict and set(value) <= {'id', 'name'}
              and type(value.get('id')) is str and value['id'] == j.TENANT
              and ('name' not in value or type(value['name']) is str),
              'Complete correct-tenant organization object required')
    return dict(organizationPresent=True, organization=value)


def info(result, direct=None, cloud=False):
    row = j.load(result.stdout)
    j.require(type(row) is dict and all(type(row.get(k)) is str for k in FIELDS)
              and all(row[k] for k in FIELDS if k != 'deviceType'),
              'Complete machine-readable device metadata required')
    j.require(row['os'] == 'ubuntu' and row['cpuArchitecture'] == 'arm64', 'Independent disposable Linux metadata differs')
    # Missing Cloud organization is asserted only in the strict Swift marker.
    # Wrong tenant or malformed shape remains an ordinary driver failure.
    organization_result(row, allow_missing=cloud)
    if direct is not None:
        j.require(all(row[k] == direct[k] for k in FIELDS), 'Cloud metadata differs from the direct enrolled Agent')
    return row


def missing_asset(result, missing):
    envelope = j.load(result.stderr)
    error = envelope.get('error') if type(envelope) is dict else None
    j.require(result.returncode == 4 and not result.stdout and type(envelope) is dict
              and set(envelope) == {'error'} and type(error) is dict
              and set(error) == {'code', 'exit', 'retryable', 'message', 'next_steps'}
              and error.get('code') == 'no_device' and error.get('exit') == 4
              and error.get('retryable') is False and missing in error.get('message', '')
              and type(error['next_steps']) is list and all(type(s) is str for s in error['next_steps']),
              'Unknown explicit asset must fail without falling back to the reachable direct Agent')


def presence_record(data):
    for line in data.splitlines():
        try:row = j.load(line)
        except (ValueError, AssertionError):continue
        if type(row) is dict and row.get('msg') == 'registered presence with cloud relay' and row.get('level') == 'info':
            endpoint = row.get('endpoint')
            j.require(type(endpoint) is str and endpoint and not any(ord(c) <= 32 for c in endpoint)
                      and not any(c in endpoint for c in ('?', '#', '\\', '%')), 'Valid broker locator required')
            url = urlsplit(endpoint if '://' in endpoint else '//' + endpoint)
            j.require((url.scheme == 'https' or not url.scheme)
                      and bool(url.hostname) and url.username is None and url.password is None
                      and (not url.path or (url.scheme == 'https' and url.path == '/')) and not url.netloc.endswith(':')
                      and (url.port == 443 or (url.scheme == 'https' and url.port is None)),
                      'This reviewed CLI policy requires the real Cloud-selected public broker on TCP443')
            return dict(message=row['msg'], endpoint=endpoint)
    return None


class CloudInfoJourney(j.Journey):
    def __init__(self, *args):
        self.reads_due = self.reads_attempted = self.policy_probed = False
        self.cloud_calls = 0
        j.require(os.environ.get('WENDY_E2E_DEV_CLOUD_INFO') == 'true', 'Separate disposable Cloud-read opt-in required')
        for key in ('WENDY_BROKER_URL', 'WENDY_DEVICE_CLOUD_URL', 'WENDY_CLOUD_GRANT_ISSUER'):
            j.require(not os.environ.get(key), 'Ambient upstream override refused')
        super().__init__(*args)
        # The qualified local-only fixture intentionally never registers presence.
        # This separate journey enables normal networking on its owned Agent only.
        (self.agent.config/'network-access').write_text('network\n')

    def probe_policy(self, address, name):
        result = subprocess.run([sys.executable, '-BI', str(POLICY), 'probe', address],
                                env={'PATH': os.environ['PATH']}, capture_output=True, text=True, timeout=10)
        if result.returncode:
            details = j.load(result.stderr)
            j.require(type(details) is dict and set(details) == {'phase', 'failureClass', 'errno', 'step', 'abi'}
                      and details['phase'] == 'cli-tcp443-policy', 'Expected bounded policy failure metadata')
            j.atomic(self.artifacts/name, details)
        j.require(result.returncode == 0 and not result.stderr, 'TCP443 policy/positive reachable-Agent probe failed')
        row = j.load(result.stdout)
        j.require(row.get('unrestrictedReachable') is True and row.get('guardedErrno') == 13
                  and row.get('allowedTCPPorts') == [443] and row.get('abi', 0) >= 4 and row.get('target') == address,
                  'Exact local-policy positive/negative controls required')
        j.atomic(self.artifacts/name, row)

    def spawn(self):
        super().spawn()
        if not self.policy_probed:
            self.probe_policy(self.agent.address, 'dev-cloud-policy-before-enrollment.json')
            self.policy_probed = True

    def cloud_call(self, args, success=True):
        self.cloud_calls += 1
        receipt = self.artifacts/f'dev-cloud-route-{self.cloud_calls}.json'
        wrapper = self.root/f'cloud-cli-{self.cloud_calls}'
        # A tiny exec launcher lets the unchanged call recorder observe the same
        # PID as the real CLI, without a new runner or product transport switch.
        program = ('#!' + sys.executable + '\nimport runpy,sys\n'
                   + 'sys.argv=' + repr([str(POLICY), 'exec', str(receipt), str(self.cli)]) + '+sys.argv[1:]\n'
                   + 'runpy.run_path(' + repr(str(POLICY)) + ',run_name="__main__")\n')
        fd = os.open(wrapper, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o700)
        with os.fdopen(fd, 'w') as stream:stream.write(program)
        original = self.cli
        try:
            self.cli = wrapper
            result = self.call(args, device=False, success=success)
        finally:
            self.cli = original
        policy = j.load(receipt.read_bytes())
        j.require(policy.get('policyInstalled') is True and policy.get('allowedTCPPorts') == [443]
                  and policy.get('abi', 0) >= 4 and policy.get('pid') == self.calls[-1]['pid']
                  and type(policy.get('startTicks')) is int and policy['startTicks'] > 0
                  and policy.get('cliSHA256') == hashlib.sha256(original.read_bytes()).hexdigest(),
                  'Actual CLI PID/binary must inherit the verified route policy')
        return result

    def read_cloud_info(self):
        def phase(name):
            self.state['cloudReadPhase'] = name; self.save()
        def observed(result, name):
            row = j.load(result.stdout)
            j.require(type(row) is dict, 'One machine-readable info object required')
            j.atomic(self.artifacts/name, dict({k: row.get(k) for k in (*FIELDS, 'organization')},
                                              organizationPresent='organization' in row))
            return result
        phase('presence')
        leaf = self.leaf()
        j.require(all(leaf[k] == self.state['leaf'][k] for k in ('principal', 'fingerprint', 'serial')),
                  'Original installed device binding changed')
        # Normal presence registration starts asynchronously after enrollment.
        log = self.root/f'agent-{len(self.agent.records)+1}.stderr.log'
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            j.require(self.agent.process.poll() is None, 'Enrolled Agent exited before real relay presence')
            j.require(not log.exists() or log.stat().st_size <= 8*1024*1024, 'Presence diagnostic exceeded bound')
            presence = presence_record(log.read_bytes()) if log.exists() else None
            if presence:
                j.atomic(self.artifacts/'dev-cloud-relay-presence.json', presence)
                break
            time.sleep(.1)
        else:raise AssertionError('No real Cloud relay presence; preserve Agent diagnostics and retire exact asset')
        host, port = self.agent.address.rsplit(':', 1)
        phase('enrolled-device-policy')
        self.probe_policy(f'{host}:{int(port)+1}', 'dev-cloud-policy-enrolled-agent.json')
        phase('direct-info')
        direct = info(observed(self.call(['device', 'info', '--read-only']), 'dev-cloud-direct-info.json'))
        rows = self.roster()
        selected = j.selected(rows, self.state['name'], self.state['assetId'], self.state['deviceId'])
        selector = selected['selector']  # Use the actual emitted value verbatim.
        organizations = []
        for index, args in enumerate([
                ['device', 'info', '--read-only', '--device', selector],
                ['cloud', 'device', 'info', '--read-only', '--device', self.state['assetId'], '--cloud-grpc', j.ENDPOINT]]):
            phase('discovered-selector-info' if index == 0 else 'cloud-uuid-info')
            result = self.cloud_call(args)
            j.require(result.stderr == f"Connecting to {self.state['name']} via cloud tunnel...\n",
                      'Selected Cloud tunnel notice required; no LAN fallback')
            row = info(observed(result, f'dev-cloud-selected-info-{index+1}.json'), direct, cloud=True)
            organizations.append(organization_result(row, allow_missing=True))
            j.require(self.leaf()['fingerprint'] == leaf['fingerprint'], 'Read changed installed leaf')
        missing = str(uuid.uuid4())
        j.require(not any(r.get('id') == missing for r in rows), 'Missing selector must be independently absent')
        missing_selector = f'cloud://{j.ENDPOINT}/tenant/{j.TENANT}/asset/{missing}'
        phase('unknown-selector')
        refused = self.cloud_call(['device', 'info', '--read-only', '--device', missing_selector], success=False)
        missing_asset(refused, missing)
        j.atomic(self.artifacts/'dev-cloud-info.json', dict(assetId=self.state['assetId'], principal=leaf['principal'],
                 selector=selector, metadata={k: direct[k] for k in FIELDS}, tenant=j.TENANT,
                 directOrganization=direct['organization'], cloudOrganizations=organizations,
                 cloudReadCommands=2, missingExplicitAssetRefused=True, rawJSONProvesExactDeviceIdentity=False,
                 identitySource='normal expected-peer mTLS plus issued-leaf/Cloud-row binding', devicePortsDeniedForCLI=True))
        phase('verified')

    def retire(self):
        if self.reads_due and not self.reads_attempted:
            self.reads_attempted = True
            self.read_cloud_info()
        return super().retire()

    def exercise(self):
        self.reads_due = True
        try:
            super().exercise()
            print(SUCCESS, flush=True)
        finally:
            # Failure cleanup performs normal retirement without repeating reads.
            self.reads_due = False


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ('cli', 'agent', 'artifacts'):parser.add_argument('--'+arg, type=Path, required=True)
    args = parser.parse_args(); os.umask(0o077)
    def interrupted(signum, frame):
        raise InterruptedError('Fixture interrupted; retain the exact enrolled identity')
    signal.signal(signal.SIGTERM, interrupted)
    journey = CloudInfoJourney.__new__(CloudInfoJourney)
    try:
        journey.__init__(args.cli, args.agent, args.artifacts)
        journey.exercise()
    finally:
        if hasattr(journey, 'state'):journey.clean()


if __name__ == '__main__':
    try:main()
    except BaseException:
        sys.exit('Disposable Cloud info failed; preserve exact phase receipts and signed cleanup outcome. No retry.')
