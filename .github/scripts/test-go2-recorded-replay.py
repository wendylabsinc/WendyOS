#!/usr/bin/env python3
"""Replay a prepared Go2 recording only in an explicitly confirmed VM.

No VM creation, module installation/loading, host service changes or robot access.
"""
import argparse
import importlib.util
import json
import os
from pathlib import Path
import signal
import subprocess
import uuid

ROOT = Path(__file__).resolve().parents[2]
SCRIPTS = ROOT / '.github/scripts'

def module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    value = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(value)
    return value

GUARDIAN = module('recorded_guardian', SCRIPTS / 'run-owned-media-test.py')
SWIFT_CLI = None

def swift_cli_path(require_process_runner=False):
    global SWIFT_CLI
    configured = os.environ.get('WENDY_SWIFT_E2E_TESTING_BIN')
    if configured:
        candidate = Path(configured).resolve(strict=True)
        if not candidate.is_file() or not os.access(candidate, os.X_OK):
            raise ValueError('WENDY_SWIFT_E2E_TESTING_BIN must name an executable')
        if require_process_runner:
            runner = candidate.with_name('wendy-e2e-process')
            if not runner.is_file() or not os.access(runner, os.X_OK):
                raise ValueError('WENDY_SWIFT_E2E_TESTING_BIN requires its sibling wendy-e2e-process')
        return candidate
    if SWIFT_CLI is None:
        package = ROOT / 'swift/WendyE2ETests'
        subprocess.run(['swift', 'build', '--package-path', str(package), '--product', 'swift-e2e-testing'],
                       cwd=ROOT, check=True, timeout=900)
        result = subprocess.run(['swift', 'build', '--package-path', str(package), '--show-bin-path'],
                                cwd=ROOT, check=True, capture_output=True, text=True, timeout=30)
        SWIFT_CLI = Path(result.stdout.strip()) / 'swift-e2e-testing'
    if require_process_runner:
        package = ROOT / 'swift/WendyE2ETests'
        runner = SWIFT_CLI.with_name('wendy-e2e-process')
        if not runner.is_file() or not os.access(runner, os.X_OK):
            subprocess.run(['swift', 'build', '--package-path', str(package), '--product', 'wendy-e2e-process'],
                           cwd=ROOT, check=True, timeout=900)
        if not runner.is_file() or not os.access(runner, os.X_OK):
            raise ValueError('Swift package did not produce its sibling wendy-e2e-process')
    return SWIFT_CLI

def swift_verify_prepared(prepared, confirm_serial, expected_manifest_hash=None):
    arguments = [
        str(swift_cli_path()), 'go2-recording-archive', 'verify-prepared',
        '--archive', str(prepared / 'corpus'), '--plan', str(prepared / 'plan.json'),
        '--provenance', str(prepared / 'provenance'), '--manifest', str(prepared / 'replay.json'),
        '--confirm-robot-serial', confirm_serial,
    ]
    if expected_manifest_hash is not None:
        arguments.extend(['--expected-manifest-sha256', expected_manifest_hash])
    result = subprocess.run(arguments, cwd=ROOT, check=False, capture_output=True,
                            text=True, timeout=120)
    if result.returncode:
        raise ValueError('Swift prepared replay verification failed: '+result.stderr.strip())
    return json.loads(result.stdout)

def swift_replay_result(name, exit_code, log, manifest_hash, expected_error=None):
    arguments = [
        str(swift_cli_path()), 'go2-replay-result', '--name', name,
        '--exit-code', str(exit_code), '--log', str(log),
        '--manifest-sha256', manifest_hash,
    ]
    if expected_error is not None:
        arguments.extend(['--expected-error', expected_error])
    result = subprocess.run(arguments, cwd=ROOT, check=False, capture_output=True,
                            text=True, timeout=30)
    if result.returncode:
        raise ValueError('Swift replay result validation failed: '+result.stderr.strip())

def swift_replay_build(cli, output, env):
    log = output / 'build-inputs.log'
    with log.open('xb') as stream:
        code = GUARDIAN.run(
            [str(cli), 'go2-replay-build', '--repository', str(ROOT), '--output', str(output)],
            3200, cwd=ROOT, env=env, stdout=stream, stderr=stream
        )
    if code:
        raise ValueError(f'Swift Go2 replay input build failed({code}): {log}')
    return json.loads(log.read_text())

def swift_replay_preflight(cli, phase, output, env):
    arguments = [str(cli), 'go2-replay-preflight', '--phase', phase]
    if output is not None:
        arguments.extend(['--output', str(output)])
    if phase == 'media':
        if output is None:
            raise ValueError('media replay preflight requires an output directory')
        log = output / 'media-preflight.log'
        with log.open('xb') as stream:
            code = GUARDIAN.run(
                arguments, 720, cwd=ROOT, env=env, stdout=stream, stderr=stream
            )
        if code:
            raise ValueError(f'Swift Go2 replay preflight failed({code}): {log}')
        return
    result = subprocess.run(
        arguments,
        cwd=ROOT, env=env, check=False, capture_output=True, text=True, timeout=90
    )
    if result.returncode:
        raise ValueError('Swift Go2 replay preflight failed: '+result.stderr.strip())

def execute(args):
    prepared = args.prepared.resolve(strict=True)
    prepared_evidence = swift_verify_prepared(prepared, args.confirm_robot_serial)
    manifest = prepared_evidence['manifest']
    host_preflight_cli = swift_cli_path()
    swift_replay_preflight(host_preflight_cli, 'host', None, os.environ.copy())
    expected_manifest_hash=prepared_evidence['replay_manifest_sha256']
    def verify_prepared():
        swift_verify_prepared(prepared, args.confirm_robot_serial, expected_manifest_hash)
    output = prepared / ('run-'+uuid.uuid4().hex)
    output.mkdir(mode=0o700)
    env = dict(os.environ, WENDY_GO2_VM_BOOT_ID=args.confirm_vm_boot_id or '',
               WENDY_GO2_VM_PRODUCT_UUID=args.confirm_vm_product_uuid or '', WENDY_GO2_RECORDING=str(prepared / 'corpus'))
    evidence = {'physical_acceptance':'not_run','recording_sha256':manifest['recording_sha256'],
                'plan_sha256':manifest['plan_sha256'],'replay_manifest_sha256':expected_manifest_hash,'source_hashes':{},'replay_passed':False,'cases':{},'cleanup':'not_run'}
    counter=0
    owned_label=None
    namespace_drained=True
    def interrupted(signum, _frame):
        raise InterruptedError(f'interrupted by signal {signum}')
    handlers={sig:signal.signal(sig,interrupted) for sig in (signal.SIGINT,signal.SIGTERM)}
    def command(argv, timeout=120, check=True):
        nonlocal counter
        counter+=1
        log=output/f'command-{counter:02d}.log'
        cli=swift_cli_path(require_process_runner=True)
        owned=['go2-owned-command','--timeout',str(timeout),'--log',str(log),'--',*map(str,argv)]
        code=GUARDIAN.run([str(cli),*owned],timeout+20,cwd=ROOT,env=env)
        if check and code:raise ValueError(f'command failed({code}): {log}')
        return code,log
    admission_cli = swift_cli_path(require_process_runner=True)
    admission_env=['env','PATH='+os.environ['PATH'],
                   'WENDY_SWIFT_E2E_TESTING_BIN='+str(admission_cli)]
    for key in ('GITHUB_ACTIONS','RUNNER_ENVIRONMENT','WENDY_GO2_VM_BOOT_ID','WENDY_GO2_VM_PRODUCT_UUID','WENDY_GO2_RECORDING'):
        admission_env.append(key+'='+env.get(key,''))
    try:
        _,log=command(['sudo','-n',*admission_env,str(admission_cli),'go2-replay-admission'])
        evidence['admission']=json.loads(log.read_text())
        swift_replay_preflight(admission_cli, 'media', output, env)
        if Path('/dev/video128').exists() or Path('/dev/video128').is_symlink():raise ValueError('reserved video128 is already occupied')
        build_evidence=swift_replay_build(admission_cli, output, env)
        evidence['replay_source_commit']=build_evidence['replay_source_commit']
        evidence['binary_sha256']=build_evidence['binary_sha256']
        evidence['source_hashes']=build_evidence['source_hashes']
        mutations=build_evidence['mutations']
        host_pid_namespace=os.readlink('/proc/self/ns/pid')
        for replay_case in [{'name':'normal'},*mutations]:
            name=replay_case['name']
            expected=replay_case.get('expected_error')
            label='ci-go2-'+uuid.uuid4().hex[:12]
            if Path('/dev/video128').exists() or Path('/dev/video128').is_symlink():raise ValueError('reserved camera was occupied before replay')
            verify_prepared()
            _, clean_log=command(['git','status','--porcelain','--untracked-files=all'])
            _, head_log=command(['git','rev-parse','HEAD'])
            if clean_log.read_text().strip() or head_log.read_text().strip()!=evidence['replay_source_commit']:
                raise ValueError('reviewed checkout changed during replay')
            owned_label=label
            namespace_drained=False
            code,log=command(['sudo','-n',*admission_env,'WENDY_GO2_CAMERA_LABEL='+label,'python3',str(SCRIPTS/'run-owned-media-test.py'),'--timeout','180','--','unshare','--mount','--pid','--fork','--kill-child=KILL','--mount-proc','bash',str(SCRIPTS/'run-go2-recorded-kernel.sh'),str(output/(name+'.test')),str(output/'capture.test'),host_pid_namespace],200,False)
            if code>=124:
                evidence['cleanup']='uncertain namespace drain; retained owned node '+label
                raise ValueError(evidence['cleanup'])
            namespace_drained=True
            command(['sudo','-n',*admission_env,str(admission_cli),'go2-camera-cleanup','--label',label])
            owned_label=None
            evidence['cleanup']='owned namespace drained and exact-label node removed'
            verify_prepared()
            swift_replay_result(name, code, log, expected_manifest_hash, expected)
            evidence['cases'][name]={'passed':True,'log':log.name}
        evidence['replay_passed']=True
    finally:
        for sig in handlers:signal.signal(sig,signal.SIG_IGN)
        try:
            if owned_label is not None:
                evidence['replay_passed']=False
                if namespace_drained:
                    try:
                        command(['sudo','-n',*admission_env,str(admission_cli),'go2-camera-cleanup','--label',owned_label])
                        owned_label=None
                        evidence['cleanup']='owned namespace drained and exact-label node removed after failure'
                    except BaseException as error:
                        evidence['cleanup']='cleanup failed; retained resources: '+str(error)
                else:
                    evidence['cleanup']='namespace drain uncertain; retained owned node '+owned_label
            (output/'evidence.json').write_text(json.dumps(evidence,indent=2)+'\n')
            if owned_label is None:
                for binary in output.glob('*.test'):binary.unlink()
        finally:
            for sig,handler in handlers.items():signal.signal(sig,handler)
    print('Recorded native/kernel/OCI replay and controls passed; physical acceptance remains operator-reviewed: '+str(output))


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    sub=parser.add_subparsers(dest='command',required=True)
    run=sub.add_parser('run');run.add_argument('--prepared',type=Path,required=True)
    run.add_argument('--confirm-robot-serial',required=True)
    run.add_argument('--confirm-vm-boot-id');run.add_argument('--confirm-vm-product-uuid')
    args=parser.parse_args()
    execute(args)

if __name__=='__main__':main()
