#!/usr/bin/env python3
"""Supervise the Swift Go2 replay coordinator and its exact recovery command."""
import argparse
import importlib.util
import os
from pathlib import Path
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
        runner = SWIFT_CLI.with_name('wendy-e2e-process')
        if not runner.is_file() or not os.access(runner, os.X_OK):
            package = ROOT / 'swift/WendyE2ETests'
            subprocess.run(['swift', 'build', '--package-path', str(package), '--product', 'wendy-e2e-process'],
                           cwd=ROOT, check=True, timeout=900)
        if not runner.is_file() or not os.access(runner, os.X_OK):
            raise ValueError('Swift package did not produce its sibling wendy-e2e-process')
    return SWIFT_CLI


def execute(args):
    prepared = args.prepared.resolve(strict=True)
    cli = swift_cli_path(require_process_runner=True)

    run_name = 'run-' + uuid.uuid4().hex
    output = prepared / run_name
    environment = dict(
        os.environ,
        WENDY_SWIFT_E2E_TESTING_BIN=str(cli),
        WENDY_GO2_VM_BOOT_ID=args.confirm_vm_boot_id or '',
        WENDY_GO2_VM_PRODUCT_UUID=args.confirm_vm_product_uuid or '',
        WENDY_GO2_RECORDING=str(prepared / 'corpus'),
    )
    command = [
        str(cli), 'go2-recorded-replay-run',
        '--prepared', str(prepared),
        '--confirm-robot-serial', args.confirm_robot_serial,
        '--output-directory', str(output),
    ]
    if args.confirm_vm_boot_id:
        command.extend(['--confirm-vm-boot-id', args.confirm_vm_boot_id])
    if args.confirm_vm_product_uuid:
        command.extend(['--confirm-vm-product-uuid', args.confirm_vm_product_uuid])

    supervisor_log = prepared / (run_name + '.supervisor.log')
    status = 125
    supervisor_log_created = False
    recovery_status = None
    recovery_log = prepared / (run_name + '.recovery.log')
    recovery_log_created = False
    try:
        with supervisor_log.open('xb') as stream:
            supervisor_log_created = True
            os.fchmod(stream.fileno(), 0o600)
            status = GUARDIAN.run(
                command, 7200, cwd=ROOT, env=environment, stdout=stream, stderr=stream
            )
    finally:
        if os.path.lexists(output):
            recovery_command = [
                str(cli), 'go2-replay-recover',
                '--prepared', str(prepared),
                '--output-directory', str(output),
            ]
            if status == 0:
                recovery_command.append('--coordinator-succeeded')
            try:
                with recovery_log.open('xb') as stream:
                    recovery_log_created = True
                    os.fchmod(stream.fileno(), 0o600)
                    recovery_status = GUARDIAN.run(
                        recovery_command, 160, cwd=ROOT, env=environment,
                        stdout=stream, stderr=stream,
                    )
            finally:
                if recovery_status == 0:
                    if supervisor_log_created:
                        os.replace(supervisor_log, output / 'supervisor.log')
                    if recovery_log_created:
                        os.replace(recovery_log, output / 'recovery.log')

    if status:
        raise ValueError(
            f'Swift Go2 replay coordinator failed ({status}); '
            f'coordinator log: {supervisor_log}; recovery status: {recovery_status}; '
            f'recovery log: {recovery_log}'
        )
    if recovery_status != 0:
        raise ValueError(
            f'Swift Go2 recovery did not verify ({recovery_status}); '
            f'preserve {output}; coordinator log: {supervisor_log}; recovery log: {recovery_log}'
        )
    print(
        'Recorded native/kernel/OCI replay and controls passed; physical acceptance remains operator-reviewed: '
        + str(output)
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='command', required=True)
    run = sub.add_parser('run')
    run.add_argument('--prepared', type=Path, required=True)
    run.add_argument('--confirm-robot-serial', required=True)
    run.add_argument('--confirm-vm-boot-id')
    run.add_argument('--confirm-vm-product-uuid')
    execute(parser.parse_args())


if __name__ == '__main__':
    main()
