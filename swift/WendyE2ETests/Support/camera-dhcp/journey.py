"""Observe a real DHCP exchange, kernel configuration and the managed Agent's reservation."""
import contextlib
import ctypes
import ipaddress
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

# Python isolated mode omits even the script's directory from the import path.
HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from topology import AGENT_MAC, CLIENT_MAC, NEXT_MAC, OTHER_MAC, PORT, ROOT, check, ip, managed_agent_pid, require
from wire import dora, packets


def wait(predicate, seconds=5):
    until = time.monotonic()+seconds
    while True:
        result = predicate()
        if result:
            return result
        require(time.monotonic()<until, 'timed out: '+predicate.__name__)
        time.sleep(.1)


@contextlib.contextmanager
def child(argv, **kwargs):
    parent = os.getpid()
    def stop_on_parent_exit():
        if ctypes.CDLL(None).prctl(1,signal.SIGKILL,0,0,0) != 0 or os.getppid() != parent:
            os._exit(125)
    p = subprocess.Popen(argv, start_new_session=True, preexec_fn=stop_on_parent_exit, **kwargs)
    try:
        yield p
    finally:
        if p.poll() is None:
            os.killpg(p.pid,signal.SIGTERM)
            try:
                p.wait(2)
            except subprocess.TimeoutExpired:
                os.killpg(p.pid,signal.SIGKILL)
                p.wait(3)


def addresses(ns, dev):
    link = check()[ns][dev]
    # A family-filtered dump can omit an addressless link. Require its row in
    # the unfiltered dump and correlate it with the verified veth topology.
    row, = ip(ns, 'addr', 'show', 'dev', dev)
    require(all(row[k] == link[k] for k in ('ifname', 'ifindex', 'address'))
            and {'UP', 'LOWER_UP'} <= set(row['flags']), 'address dump lost the owned link')
    entries = row['addr_info']
    require(isinstance(entries, list) and all(a['family'] in ('inet', 'inet6') for a in entries),
            'invalid interface address inventory')
    return [f"{a['local']}/{a['prefixlen']}" for a in entries if a['family'] == 'inet']


def server_sockets():
    return {f'socket:[{c[9]}]' for line in Path('/proc/net/udp').read_text().splitlines()[1:]
            if (c:=line.split())[1].endswith(':0043')}


def fds(proc):
    result = set()
    for fd in (proc/'fd').iterdir():
        try:
            result.add(os.readlink(fd))
        except FileNotFoundError:
            continue
    return result


class ManagedAgent:
    def __init__(self):
        env = os.environ
        run = Path(env['WENDY_E2E_RUN_DIR'])
        self.pid = managed_agent_pid()
        proc = Path('/proc')/str(self.pid)
        require(env['WENDY_E2E_DEVICE_ADDRESS'] == '127.0.0.1:50051' and not any(env.get(k) for k in
                ('WENDY_E2E_AGENT_ADDRESS','WENDY_E2E_CLI_ADDRESS','WENDY_AGENT_SOCKET')), 'unexpected target')
        listeners = set()
        for table in ('tcp','tcp6'):
            for line in Path('/proc/net',table).read_text().splitlines()[1:]:
                c = line.split()
                if c[3]=='0A' and int(c[1].split(':')[1],16)==50051:
                    listeners.add(f'socket:[{c[9]}]')
        require(listeners and listeners <= fds(proc),'foreign target listener')
        self.config = run/'managed-agent/config'
        en = (proc/'environ').read_bytes().split(b'\0')
        require(os.fsencode('WENDY_CONFIG_PATH='+str(self.config)) in en and self.config.resolve()==self.config
                and self.config.stat().st_uid == 0, 'unexpected managed configuration')
        self.cli = str(Path(env['WENDY_E2E_CLI_BIN_DIR'])/'wendy')
        self.calls = []

    def call(self, action):
        args = [self.cli,'--device','127.0.0.1:50051','--json','device','camera','dhcp',action]
        if action != 'status':
            args.append(PORT)
        with child(args,stdout=subprocess.PIPE) as p:
            self.calls.append(p.pid)
            raw, _ = p.communicate(timeout=10)
            require(p.returncode == 0, f'{action} exited {p.returncode}')
        reply = json.loads(raw)
        require(not reply.get('configuration_error') and not reply.get('interface_error'),reply)
        row, = reply['interfaces']
        require(row['interface_name']==PORT and all(row.get(k) is True for k in ('present','carrier','up')),row)
        return row

    def lease_snapshot(self, server):
        path = self.config/('camera-dhcp-leases-'+server+'.json')
        saved = json.loads(path.read_bytes())
        return dict(version=saved['version'], bootId=saved['bootId'],
                    currentBoot=Path('/proc/sys/kernel/random/boot_id').read_text().strip(),
                    now=time.clock_gettime_ns(time.CLOCK_BOOTTIME),
                    matching=[e for e in saved['leases'] if e.get('mac')==CLIENT_MAC])

    def lease(self, server, address):
        snapshot = self.lease_snapshot(server)
        require(snapshot['version']==2 and snapshot['bootId']==snapshot['currentBoot'], 'invalid persisted lease identity')
        entry, = snapshot['matching']
        now = snapshot['now']
        require(entry['address']==address and not entry.get('quarantined') and
                now < entry['expiresAfterBootNanos'] <= now+43_200_000_000_000,entry)
        return entry


def state(row, expected, enabled, serving):
    require((row['state'],row.get('enabled',False),row.get('serving',False))==(expected,enabled,serving)
            and isinstance(row.get('detail'),str) and row['detail'],row)
    return expected


def capture_client(label, mac, *, no_lease=False, decode=True):
    check()
    path = ROOT/(label+'.pcap')
    log = ROOT/(label+'.capture.log')
    require(not path.exists(), 'already used capture phase')
    with log.open('xb') as diag, child([str(ROOT/'bin/tcpdump'),'-Z','root','-U','-p','-n','-i',PORT,'-s','0','-w',str(path),
            'udp and (port 67 or port 68)'],stdout=subprocess.DEVNULL,stderr=diag) as tcp:
        def listening():
            require(tcp.poll() is None,log.read_text())
            return 'listening on' in log.read_text()
        wait(listening)
        args = [str(ROOT/'bin/ip'),'netns','exec','camclient',str(ROOT/'busybox'),'udhcpc','-i','client0',
                '-f','-n','-q','-B','-t','3' if no_lease else '42','-T','2','-s',str(HERE/'bound.py')]
        with (ROOT/(label+'.client.log')).open('xb') as out, child(args,stdout=out,stderr=subprocess.STDOUT) as client:
            rc = client.wait(12 if no_lease else 92)
        require(rc == (1 if no_lease else 0),f'udhcpc {label} exited {rc}')
        # Allow the packet socket time to deliver its final buffer before flushing the capture.
        time.sleep(1.2)
        require(tcp.poll() is None,'capture exited before the observation ended')
        tcp.send_signal(signal.SIGINT)
        require(tcp.wait(4)==0,'tcpdump exit')
    require('0 packets dropped by kernel' in log.read_text().splitlines(),log.read_text())
    rows = packets(path) if decode else []
    if decode:
        require(any(p['source']==mac and p['mac']==mac and p['kind']==1 for p in rows),'missing client DISCOVER')
    if no_lease:
        require(not (ROOT/'bound.json').exists() and not addresses('camclient','client0'), 'client bound after disable')
        if decode:
            require(not any(p['kind'] in (2,5,6) for p in rows), 'DHCP replied after disable')
        return None,rows
    bound = json.loads((ROOT/'bound.json').read_bytes())
    require(addresses('camclient','client0') == [bound['address']+'/24'], 'callback and client netlink differ')
    return bound,rows


def fresh_client(bound, mac):
    check()
    subprocess.run(['ip','-n','camclient','addr','del',bound['address']+'/24','dev','client0'],check=True,timeout=3)
    for options in (['down'],['address',mac],['up']):
        subprocess.run(['ip','-n','camclient','link','set','dev','client0',*options],check=True,timeout=3)
    (ROOT/'bound.json').unlink()
    wait(lambda: not addresses('camclient','client0') and ip('camclient','link','show','client0')[0]['address']==mac)


def verify_withdrawal():
    wait(lambda: not addresses('camagent',PORT) and not server_sockets() and
         not ip('camagent','-4','route','show','dev',PORT))


@contextlib.contextmanager
def competing_server(label):
    check()
    args = [str(ROOT/'bin/ip'),'netns','exec','camother',str(ROOT/'bin/dnsmasq'),'--keep-in-foreground','--conf-file=/dev/null',
            '--port=0','--bind-interfaces','--interface=other0','--except-interface=lo','--user=root','--group=root',
            '--dhcp-range=192.0.2.50,192.0.2.149,255.255.255.0,5m','--dhcp-broadcast','--no-ping',
            '--dhcp-option=3','--dhcp-option=6','--dhcp-leasefile='+str(ROOT/(label+'.leases')),
            '--pid-file='+str(ROOT/(label+'.pid')),'--log-dhcp']
    with (ROOT/(label+'.dnsmasq.log')).open('xb') as log, child(args,stdout=log,stderr=subprocess.STDOUT) as other:
        def ready():
            require(other.poll() is None,'dnsmasq exited')
            return any(l.split()[1].endswith(':0043') and f'socket:[{l.split()[9]}]' in fds(Path('/proc')/str(other.pid))
                       for l in Path(f'/proc/{other.pid}/net/udp').read_text().splitlines()[1:])
        wait(ready)
        yield


def run(mode, agent):
    states = [state(agent.call('status'),'disabled',False,False)]
    allow = agent.config/'camera-dhcp-interfaces'
    states.append(state(agent.call('enable'),'waiting',True,False))
    require(allow.read_text().splitlines()==[PORT] and not addresses('camagent',PORT),'wrong opt-in')
    first, rows = capture_client('initial',CLIENT_MAC,decode=mode!='lease')
    addr,server = first['address'],first['server']
    subnet = ipaddress.IPv4Interface(server+'/24').network
    require(subnet.subnet_of(ipaddress.IPv4Network('10.98.0.0/16')) and server==str(subnet[1]) and
            ipaddress.IPv4Address(addr) in subnet and 50<=int(addr.split('.')[-1])<=149,'wrong pool')
    xid = dora(rows,CLIENT_MAC,addr,server,AGENT_MAC) if mode!='lease' else None
    row = agent.call('status')
    states.append(state(row,'serving',True,True))
    cidr, = addresses('camagent',PORT)
    require(cidr == server+'/24' and server_sockets() and server_sockets() <= fds(Path('/proc')/str(agent.pid)),
            'wrong serving socket/address')
    lease = agent.lease_snapshot(server) if mode=='lease' else agent.lease(server,addr)
    competitor = None
    if mode=='competition':
        fresh_client(first,NEXT_MAC)
        with competing_server("competitor"):
            trigger, traffic = capture_client('foreign-offer',NEXT_MAC)
            require(any(p['source']==OTHER_MAC and p['mac']==NEXT_MAC and p['kind'] in (2,5) and
                        p['server']=='192.0.2.1' for p in traffic),'no incoming competing offer')
            verify_withdrawal()
            blocked = agent.call('status')
            states.append(state(blocked,'blocked',True,False))
            require('competing dhcp' in blocked['detail'].lower() and allow.read_text().splitlines()==[PORT],blocked)
            fresh_client(trigger,NEXT_MAC)
            again, traffic = capture_client('foreign-only',NEXT_MAC)
            competitor = again['server']
            require(competitor=='192.0.2.1' and not any(p['source']==AGENT_MAC and p['kind'] in (2,5,6)
                                                     for p in traffic),'Agent still answers')
            dora(traffic,NEXT_MAC,again['address'],competitor,OTHER_MAC)
    states.append(state(agent.call('disable'),'disabled',False,False))
    verify_withdrawal()
    require(allow.read_text().strip()=='','permission survived disable')
    if mode=='lease':
        fresh_client(first,NEXT_MAC)
        capture_client('disabled',NEXT_MAC,no_lease=True,decode=False)
    result = dict(states=states,client=addr,serverCIDR=cidr,reportedAddresses=row['ipv4_addresses'],
                  competingServer=competitor,agent=agent.pid,cli=agent.calls)
    if mode=='lease':
        return dict(result, initialSnapshot=lease, retainedSnapshot=agent.lease_snapshot(server))
    retained = agent.lease(server,addr)
    require(lease==retained,'reservation changed on withdrawal')
    return dict(result,lease=lease,retained=retained,xid=xid)


def main(mode):
    check()
    agent = ManagedAgent()
    if mode in ('before','after'):
        allow = agent.config/'camera-dhcp-interfaces'
        if mode=='after' and allow.read_text().splitlines()==[PORT]:
            agent.call('disable')
        verify_withdrawal()
        require(not allow.read_text().strip(),'unexpected opt-in')
        return
    require(mode == os.environ['WENDY_E2E_CAMERA_DHCP_CASE'] and mode in ('lease','competition','cidr'),'wrong case')
    try:
        receipt = run(mode,agent)
    except BaseException:
        # The operator's cleanup still runs if an earlier observation failed. Preserve the first exception.
        try:
            check()
            agent.call('disable')
            verify_withdrawal()
        except Exception as err:
            print('DHCP cleanup failed:',err,file=sys.stderr)
        raise
    if mode!='lease':
        with (ROOT/'observed.json').open('x') as out:
            json.dump(receipt,out)
    print(json.dumps(receipt))


if __name__=='__main__':
    def interrupted(sig,frame):
        raise InterruptedError(f'camera DHCP interrupted by {sig}')
    for sig in (signal.SIGTERM,signal.SIGINT,signal.SIGHUP):
        signal.signal(sig,interrupted)
    main(sys.argv[1])
