"""Select ci- hostnames for hardware workflows from Wendy LAN discovery."""

import argparse
import json
import re
import sys


HOSTNAME = re.compile(
    r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?"
    r"(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*\.?"
)


def is_ci_hostname(host):
    return (
        isinstance(host, str)
        and len(host) <= 253
        and host.lower().startswith("ci-")
        and HOSTNAME.fullmatch(host) is not None
    )


def candidates(discovery):
    hosts = []
    for device in discovery.get("lanDevices") or []:
        host = device.get("hostname")
        if device.get("isWendyDevice") is True and is_ci_hostname(host):
            hosts.append(host.lower())
    return list(dict.fromkeys(hosts))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--hostname", help="explicit CI device hostname")
    mode.add_argument("--first", action="store_true", help="require the first eligible LAN device")
    args = parser.parse_args()

    if args.hostname is not None:
        if not is_ci_hostname(args.hostname):
            parser.error("device hostname must be a valid hostname starting with ci-")
        host = args.hostname.lower()
        hosts = [host if "." in host else host + ".local"]
    else:
        hosts = candidates(json.load(sys.stdin))
        if args.first:
            if not hosts:
                parser.error("no Wendy LAN device with a hostname starting with ci- was found")
            hosts = hosts[:1]

    print(json.dumps(hosts, separators=(",", ":")))


if __name__ == "__main__":
    main()
