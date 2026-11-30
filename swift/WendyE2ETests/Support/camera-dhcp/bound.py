#!/usr/bin/python3 -I
"""Apply the real udhcpc binding only to the sealed client's owned interface."""
import ipaddress
import json
import os
from pathlib import Path
import subprocess
import sys

root = Path('/run/wendy-e2e-camera-dhcp')
owner = json.loads((root/'owner.json').read_bytes())
if os.readlink('/proc/self/ns/net') != owner['net']['camclient'] or os.environ['interface'] != 'client0':
    raise SystemExit("unexpected DHCP client namespace or interface")
if sys.argv[1] == 'bound':
    ip = ipaddress.IPv4Interface(os.environ['ip']+'/'+os.environ['subnet'])
    server = ipaddress.IPv4Address(os.environ['serverid'])
    if ip.network.prefixlen != 24 or server not in ip.network:
        raise SystemExit("server and client disagree on the Ethernet segment")
    subprocess.run(['ip','addr','add',str(ip),'dev','client0'],check=True,timeout=3)
    with (root/'bound.json').open('x') as file:
        json.dump(dict(address=str(ip.ip),server=str(server)), file)
