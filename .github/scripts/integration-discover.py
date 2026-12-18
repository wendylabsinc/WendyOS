#!/usr/bin/env python3
"""Build the integration matrix from CI devices accessible to the runner."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import subprocess
import sys

from ci_devices import candidates

REQUIRED = ("raspberry-pi", "jetson", "qualcomm")
MAX_DEVICES = 20
# Only these fixed CLI error codes may appear in public runner logs. The
# message and next steps can include certificate details or login diagnostics.
PROBE_ERRORS = {
    "device_identity_mismatch", "device_org_mismatch", "device_tls_rejected",
    "device_auth_required", "device_unreachable", "device_offline", "device_not_resolved", "network_timeout",
    "auth_required", "auth_login_expired", "auth_certificate_failed", "auth_session_ambiguous",
    "grpc_permission_denied", "grpc_unauthenticated", "grpc_unavailable", "grpc_deadline",
}


def log(message):
    print(message, file=sys.stderr, flush=True)


def platform(device_type):
    for prefix, family in (("raspberry-pi", "raspberry-pi"),
                           ("jetson", "jetson"),
                           ("dragonwing", "qualcomm"),
                           ("qualcomm", "qualcomm")):
        if device_type == prefix or device_type.startswith(prefix + "-"):
            return family
    return None


def cli_json(wendy, *args):
    result = subprocess.run(
        [wendy, *args, "--json"], stdin=subprocess.DEVNULL,
        capture_output=True, text=True, timeout=45, check=True,
    )
    return json.loads(result.stdout)


def probe_failure(error):
    if not isinstance(error, subprocess.CalledProcessError):
        return type(error).__name__
    # In JSON mode the CLI writes the error envelope last, after any warnings.
    try:
        code = json.loads((error.stderr or "").rstrip().rpartition("\n")[2])["error"]["code"]
        if code in PROBE_ERRORS:
            return code
    except (ValueError, KeyError, TypeError):
        pass
    return f"exit {error.returncode}"


def probe(wendy, host):
    step = "device info"
    try:
        info = cli_json(wendy, "device", "info", "--device", host)
        family = platform(info.get("deviceType", ""))
        # Check an authenticated app RPC as well as hardware info. Discovery
        # advertisements and public version information do not prove access.
        step = "device apps list"
        cli_json(wendy, "device", "apps", "list", "--device", host)
        log(f"ACCESSIBLE: {host} ({info.get('deviceType') or 'unknown platform'})")
        return host, family
    except (subprocess.SubprocessError, ValueError, AttributeError) as error:
        log(f"SKIPPED inaccessible device: {host} ({step}: {probe_failure(error)})")
        return None


def select(accessible, require_platforms):
    # Reserve a slot for each required family before filling the bounded matrix.
    selected = []
    missing = []
    for family in REQUIRED:
        host = next((host for host, kind in accessible if kind == family), None)
        if host is None:
            missing.append(family)
        else:
            selected.append(host)
    if require_platforms and missing:
        raise ValueError("no accessible ci- device for required platform(s): " + ", ".join(missing))
    for host, _ in accessible:
        if host not in selected and len(selected) < MAX_DEVICES:
            selected.append(host)
    log(f"Selected {len(selected)} of {len(accessible)} accessible devices (limit {MAX_DEVICES}).")
    return selected


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--wendy", required=True)
    parser.add_argument("--require-platforms", action="store_true")
    args = parser.parse_args()
    try:
        discovery = cli_json(args.wendy, "discover", "--timeout", "10s")
        hosts = sorted(candidates(discovery))
        if any(d.get("isWendyDevice") is True and isinstance(d.get("hostname"), str)
               and d["hostname"].lower().startswith("wendyos-ci-")
               for d in discovery.get("lanDevices") or []):
            log("SKIPPED devices with the wendyos-ci- prefix. CI requires a hostname starting with ci-.")
        with ThreadPoolExecutor(max_workers=4) as pool:
            accessible = list(filter(None, pool.map(lambda host: probe(args.wendy, host), hosts)))
        print(json.dumps(select(accessible, args.require_platforms)))
    except (subprocess.SubprocessError, ValueError, AttributeError, OSError) as error:
        log(f"ERROR: integration discovery failed: {error}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
