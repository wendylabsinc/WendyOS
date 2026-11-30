"""Validate the real four-namespace Ethernet segment before a DHCP speaker is used."""
import json
import os
from pathlib import Path
import re
import stat
import subprocess

ROOT = Path('/run/wendy-e2e-camera-dhcp')
PORT = 'camera0'
AGENT_MAC = '02:70:00:00:00:01'
CLIENT_MAC = '02:70:00:00:00:02'
NEXT_MAC = '02:70:00:00:00:12'
OTHER_MAC = '02:70:00:00:00:03'
NAMES = {'camagent','camclient','camswitch','camother'}


def require(ok, detail):
    if not ok:
        raise RuntimeError(detail)


def ip(ns, *args):
    return json.loads(subprocess.check_output(['ip','-n',ns,'-j',*args], timeout=4))


def check():
    require(os.geteuid() == 0 and ROOT.resolve(strict=True) == ROOT and
            ROOT.stat().st_uid == 0 and stat.S_IMODE(ROOT.stat().st_mode) == 0o700, "unsafe fixture root")
    receipt = ROOT/'owner.json'
    require(receipt.resolve(strict=True) == receipt and receipt.stat().st_uid == 0 and
            stat.S_IMODE(receipt.stat().st_mode) == 0o600, "unsafe owner receipt")
    owner = json.loads(receipt.read_bytes())
    require(owner['boot'] == Path('/proc/sys/kernel/random/boot_id').read_text().strip(), "stale boot")
    for kind in ('net','pid','mnt'):
        here = os.readlink('/proc/self/ns/'+kind)
        initial = owner['initial'][kind]
        require(re.fullmatch(kind+r':\[[1-9][0-9]*\]',initial) and here != initial and
                here == owner['suite'][kind], 'unexpected '+kind+' namespace')
    require(owner['cgroup'] == Path('/proc/self/cgroup').read_text().strip()
            and re.fullmatch(r'0::/wendy-camera-dhcp-(lease|competition|cidr)-[0-9]+',owner['cgroup']),
            "outside owned cgroup")
    require(set(owner['net']) == NAMES and len(set(owner['net'].values())) == 4 and
            owner['initial']['net'] not in owner['net'].values() and
            owner['net']['camagent'] == owner['suite']['net'], 'invalid namespace set')
    inventory = {}
    for ns, identity in owner['net'].items():
        handle = Path('/run/netns')/ns
        require(not handle.is_symlink() and identity == f'net:[{handle.stat().st_ino}]', 'replaced '+ns)
        rows = ip(ns,'-d','link','show')
        inventory[ns] = {row['ifname']:row for row in rows}
        for family in ('-4','-6'):
            routes = ip(ns,family,'route','show','table','all')
            require(all(row.get('dst') != 'default' and not row.get('gateway') for row in routes),
                    ns+' has external routes')
    peer_ids = {ns:{row['name']:row.get('id') for row in ip(ns,'netns','list')} for ns in NAMES}
    switch = inventory['camswitch']
    require(set(switch) == {'lo','br0','sw1','sw2','sw3'} and
            switch['br0']['linkinfo']['info_kind'] == 'bridge', "unexpected switch")
    for num,(ns,dev,macs) in enumerate([('camagent',PORT,[AGENT_MAC]),('camclient','client0',[CLIENT_MAC,NEXT_MAC]),
                                         ('camother','other0',[OTHER_MAC])],1):
        require(set(inventory[ns]) == {'lo',dev}, 'unexpected interfaces in '+ns)
        end = inventory[ns][dev]
        peer = switch['sw'+str(num)]
        require(end['linkinfo']['info_kind'] == peer['linkinfo']['info_kind'] == 'veth' and
                end['address'] in macs and end.get('master') is None and peer['master'] == 'br0' and
                (end['ifindex'],end['link_index']) == (peer['link_index'],peer['ifindex']) and
                end['link_netnsid'] == peer_ids[ns]['camswitch'] == 40 and
                peer['link_netnsid'] == peer_ids['camswitch'][ns] == 40+num and
                'LOWER_UP' in end['flags'], 'unexpected cable '+dev)
    require(set(p.name for p in Path('/sys/class/net').iterdir()) == {'lo',PORT} and
            int((Path('/sys/class/net')/PORT/'ifindex').read_text()) == inventory['camagent'][PORT]['ifindex']
            and (Path('/sys/class/net')/PORT/'carrier').read_text().strip() == '1', "Agent sysfs mismatch")
    return inventory
