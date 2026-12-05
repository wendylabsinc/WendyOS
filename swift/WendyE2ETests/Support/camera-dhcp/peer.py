"""Run the independent DHCP peers and observe their isolated Linux network."""
import contextlib
import ctypes
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

HERE = Path(__file__).resolve().parent
ROOT = Path('/run/wendy-e2e-camera-dhcp')
PORT = 'camera0'
CLIENT_MAC = '02:70:00:00:00:02'
NEXT_MAC = '02:70:00:00:00:12'
OTHER_MAC = '02:70:00:00:00:03'


def require(ok, detail):
    if not ok:
        raise RuntimeError(detail)


def native(*args):
    tool = os.environ['WENDY_E2E_CAMERA_DHCP_TOOL']
    require(os.path.isabs(tool), 'expected an absolute fixture tool path')
    return subprocess.check_output([tool, 'camera-dhcp-fixture', *args], timeout=110)


def check():
    return json.loads(native('topology'))


def ip(ns, *args):
    return json.loads(subprocess.check_output(['ip','-n',ns,'-j',*args], timeout=4))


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


def managed_agent():
    env = os.environ
    run = Path(env['WENDY_E2E_RUN_DIR'])
    pid = int(native('agent-pid'))
    proc = Path('/proc')/str(pid)
    require(env['WENDY_E2E_DEVICE_ADDRESS'] == '127.0.0.1:50051' and not any(env.get(k) for k in
            ('WENDY_E2E_AGENT_ADDRESS','WENDY_E2E_CLI_ADDRESS','WENDY_AGENT_SOCKET')), 'unexpected target')
    listeners = set()
    for table in ('tcp','tcp6'):
        for line in Path('/proc/net',table).read_text().splitlines()[1:]:
            c = line.split()
            if c[3]=='0A' and int(c[1].split(':')[1],16)==50051:
                listeners.add(f'socket:[{c[9]}]')
    require(listeners and listeners <= fds(proc),'foreign target listener')
    config = run/'managed-agent/config'
    en = (proc/'environ').read_bytes().split(b'\0')
    require(os.fsencode('WENDY_CONFIG_PATH='+str(config)) in en and config.resolve()==config
            and config.stat().st_uid == 0, 'unexpected managed configuration')
    return dict(pid=pid, config=str(config))


def capture_client(label, *, no_lease=False):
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
                '-f','-n','-q','-B','-t','3' if no_lease else '42','-T','2','-s',str(HERE/'bound.sh')]
        with (ROOT/(label+'.client.log')).open('xb') as out, child(args,stdout=out,stderr=subprocess.STDOUT) as client:
            rc = client.wait(12 if no_lease else 92)
        require(rc == (1 if no_lease else 0),f'udhcpc {label} exited {rc}')
        # Allow the packet socket time to deliver its final buffer before flushing the capture.
        time.sleep(1.2)
        require(tcp.poll() is None,'capture exited before the observation ended')
        tcp.send_signal(signal.SIGINT)
        require(tcp.wait(4)==0,'tcpdump exit')
    require('0 packets dropped by kernel' in log.read_text().splitlines(),log.read_text())
    if no_lease:
        require(not (ROOT/'bound.json').exists() and not addresses('camclient','client0'), 'client bound after disable')
        return None
    bound = json.loads((ROOT/'bound.json').read_bytes())
    require(addresses('camclient','client0') == [bound['address']+'/24'], 'callback and client netlink differ')
    return bound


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


def observe(args):
    check()
    action, *options = args
    if action == 'agent' and not options:
        return managed_agent()
    if action == 'withdrawn' and not options:
        verify_withdrawal()
    elif action == 'addresses' and not options:
        return addresses('camagent', PORT)
    elif action == 'serving' and not options:
        pid = managed_agent()['pid']
        sockets = server_sockets()
        require(sockets and sockets <= fds(Path('/proc')/str(pid)), 'wrong serving socket')
        return addresses('camagent', PORT)
    elif action == 'client' and options in (['initial'], ['foreign-offer'], ['foreign-only'], ['disabled']):
        return capture_client(options[0], no_lease=options == ['disabled'])
    elif action == 'fresh-client' and not options:
        fresh_client(json.loads((ROOT/'bound.json').read_bytes()), NEXT_MAC)
    elif action == 'competitor' and not options:
        with competing_server('competitor'):
            print('ready', flush=True)
            require(sys.stdin.readline() == 'stop\n', 'missing competitor stop')
        return
    else:
        raise ValueError(args)
    return None


if __name__ == '__main__':
    def interrupted(sig, frame):
        raise InterruptedError(f'camera DHCP peer interrupted by {sig}')
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, interrupted)
    print(json.dumps(observe(sys.argv[1:])))
