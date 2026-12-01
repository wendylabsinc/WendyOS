"""Validate the real four-namespace Ethernet segment before a DHCP speaker is used."""
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import tempfile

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


def managed_agent_pid():
    run = Path(os.environ['WENDY_E2E_RUN_DIR'])
    pid = int((run/'managed-agent/pid').read_text())
    proc = Path('/proc')/str(pid)
    require(pid > 1 and (proc/'exe').samefile(Path(os.environ['WENDY_E2E_AGENT_BIN_DIR'])/'wendy-agent')
            and (proc/'ns/net').samefile('/proc/self/ns/net')
            and (proc/'cgroup').read_bytes() == Path('/proc/self/cgroup').read_bytes(), 'foreign managed Agent')
    return pid


def check_routing(ns, family, routes, rules):
    # The private namespaces start with the kernel's ordinary local/main/default rules.
    expected = ['0: from all lookup local', '32766: from all lookup main']
    if family == '-4':
        expected.append('32767: from all lookup default')
    require(isinstance(routes, list) and routes, f'{ns} {family} missing route inventory')
    policy_routes = []
    for row in routes:
        require(row.get('dst') and not {'gateway','via','nhid','nexthops'}.intersection(row),
                f'{ns} {family} external or incomplete route: {row}')
        if row['dst'] in ('default','0.0.0.0/0','::/0') or str(row.get('table')) == '18867':
            policy_routes.append(row)
    if policy_routes:
        # InitMeshUDPTProxy installs one IPv4 host-scope local default on loopback.
        # Whitelist the complete row so extra next-hop or source selectors fail closed.
        route = {'type':'local','dst':'default','dev':'lo','table':'18867','scope':'host','flags':[]}
        require(ns == 'camagent' and family == '-4' and len(policy_routes) == 1
                and dict(policy_routes[0], table=str(policy_routes[0].get('table'))) in
                (route, dict(route, protocol='boot')),
                f'{ns} {family} unexpected policy/default routes: {policy_routes}')
        managed_agent_pid()
        expected.insert(1, '18864: from all fwmark 0x40000000/0x40000000 lookup 18867')
    require(rules == expected, f'{ns} {family} unexpected policy rules: {rules}')


def check_namespace_routing(namespaces):
    # Persist all eight dumps before classifying, including the exact rows on failure.
    routing = []
    with tempfile.NamedTemporaryFile(mode='w', dir=ROOT, prefix='routing-', suffix='.log', delete=False) as log:
        for ns, identity in namespaces.items():
            for family in ('-4','-6'):
                routes = ip(ns, family, 'route', 'show', 'table', 'all')
                output = subprocess.check_output(['ip','-n',ns,family,'rule','show'], text=True, timeout=4)
                rules = [' '.join(line.split()) for line in output.splitlines()]
                log.write(json.dumps(dict(namespace=ns, identity=identity, family=family,
                                          routes=routes, rules=rules)) + '\n')
                routing.append((ns, family, routes, rules))
    for observation in routing:
        check_routing(*observation)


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
    loopback = inventory['camagent']['lo']
    require(loopback['ifindex'] == 1 and loopback['link_type'] == 'loopback'
            and 'LOOPBACK' in loopback['flags'], 'unexpected Agent loopback')
    check_namespace_routing(owner['net'])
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
