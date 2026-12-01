#!/bin/bash
# Run only inside the explicitly staged, root-operated disposable Linux guest.
set -euo pipefail
umask 077
phase=$1
state=$2
kind=$3
packet=$4
bin=$5
native=$6
support=$(cd "$(dirname "$0")" && pwd)
nonce=${state##*/local-chat-}
[[ "$nonce" =~ ^[a-f0-9-]{36}$ && "$state" == /*/local-chat-"$nonce" ]]
[[ "$kind" == short || "$kind" == cancel || "$kind" == interactive || "$kind" == service || "$kind" == read ]]
[[ "$(id -u)" == 0 && "$(uname -m)" == aarch64 && "$(hostname)" == lima-e2e-coverage-runtime ]]
. /etc/os-release
[[ "$ID:$VERSION_ID" == ubuntu:24.04 ]]
roles="$state/roles"
unit="wendy-local-chat-$nonce.service"
cg="/sys/fs/cgroup/system.slice/$unit"
unit_gone() {
    local listed
    listed=$(systemctl list-units --all --no-legend --plain "$unit")
    [[ -z "$listed" && ! -e "$cg" ]]
}
roles_drained() {
    python3 -IB - "$roles" <<'PYTHON'
import os, sys
from pathlib import Path

roles = sys.argv[1]
for process in Path('/proc').glob('[0-9]*'):
    try:
        status = (process/'status').read_text()
        uids, = [line.split()[1:] for line in status.splitlines() if line.startswith('Uid:')]
        assert not {'45191', '45192'}.intersection(uids), process
        assert os.fsencode(roles) not in (process/'mountinfo').read_bytes(), process
        for entry in (process/'cwd', process/'root', process/'exe', *(process/'fd').iterdir()):
            try:
                target = os.readlink(entry)
            except (FileNotFoundError, ProcessLookupError):
                continue
            assert target != roles and not target.startswith(roles+'/'), (process, target)
    except (FileNotFoundError, ProcessLookupError):
        continue
PYTHON
}
case "$phase" in
prepare)
    unit_gone
    roles_drained
    types=$(findmnt -rn -o FSTYPE)
    [[ -n "$types" ]]
    while IFS= read -r fs; do case "$fs" in virtiofs|9p) exit 1;; esac; done <<< "$types"
    managed=$(command -v wendy)
    selected=$(realpath -e -- "$managed")
    expected=$(realpath -e -- "$bin")
    [[ -n "$selected" && "$selected" == "$expected" ]]
    mkdir -m 700 -- "$roles"
    cp -- "$support/jail.py" "$roles/jail.py"
    timeout 120 python3 -IB "$support/prepare.py" "$roles" "$packet" "$bin" > "$state/libraries.txt"
    if [[ "$kind" == read ]]; then
        [[ "$7" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]]
        printf '%s\n' "$7" > "$state/expected-value"
        install -m 0444 "$state/expected-value" "$roles/client/project/fixture.txt"
    fi
    cmp "$bin" "$roles/client/bin/wendy"
    sha256sum "$bin" "$roles/client/bin/wendy" > "$state/cli.sha256"
    for ns in pid mnt net ipc uts; do readlink "/proc/self/ns/$ns" > "$state/outer.$ns"; done
    ;;
run)
    unit_gone
    # The service manager bounds the entire process tree, including exceptional exits.
    run_service() {
        systemd-run --unit="$unit" --wait --pipe --collect --quiet --service-type=exec \
        -p CPUQuota=400% -p MemoryMax=8G -p MemorySwapMax=0 -p TasksMax=256 \
        -p RuntimeMaxSec=540 -p TimeoutStopSec=12 -p KillMode=control-group \
        /usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C \
        unshare --net --mount --ipc --uts --propagation private --pid --fork --kill-child=KILL --mount-proc \
        /bin/bash "$support/case.sh" isolated "$state" "$kind" "$packet" "$bin" "$native"
    }
    if [[ "$kind" == interactive ]]; then
        [[ -t 0 && -t 1 ]]
        stty -opost
        run_service 2>&1 | tee "$state/service.log"
        echo "Completed interactive service $nonce"
    else
        run_service > "$state/service.log" 2>&1 || { rc=$?; cat "$state/service.log" >&2; exit "$rc"; }
    fi
    ;;
isolated)
    [[ "$$" == 1 ]]
    for ns in pid mnt net ipc uts; do
        readlink "/proc/self/ns/$ns" > "$state/inner.$ns"
        [[ "$(cat "$state/inner.$ns")" != "$(cat "$state/outer.$ns")" ]]
    done
    grep -Fx "0::/system.slice/$unit" /proc/self/cgroup
    [[ "$(cat "$cg/cpu.max")" == '400000 100000' && "$(cat "$cg/memory.max")" == 8589934592 ]]
    [[ "$(cat "$cg/memory.swap.max")" == 0 && "$(cat "$cg/pids.max")" == 256 ]]
    hostname wendy-chat-private
    ip link set lo up
    ip -j link show > "$state/links.json"
    python3 -IB - "$state/links.json" <<'PY'
import json, subprocess, sys
assert [x['ifname'] for x in json.load(open(sys.argv[1]))] == ['lo']
for family in ['-4','-6']:
    routes=json.loads(subprocess.check_output(['ip',family,'-j','route','show','table','all']))
    assert all(r['dev']=='lo' and 'gateway' not in r and r.get('dst') not in ('default','0.0.0.0/0','::/0') for r in routes)
PY
    listeners=$(ss -Hltn)
    [[ -z "$listeners" ]]
    for role in client server; do
        uid=45191; home=model
        if [[ "$role" == client ]]; then uid=45192; home=chat; fi
        for path in tmp "home/$home"; do
            mount -t tmpfs -o "size=96M,mode=0700,uid=$uid,gid=$uid,nosuid,nodev,noexec" tmpfs "$roles/$role/$path"
        done
    done
    mount -t tmpfs -o size=1M,nr_inodes=128,mode=0700,uid=45191,gid=45191,nosuid,nodev,noexec tmpfs "$roles/server/models/manifests-v2"
    sealed_model() {
        (cd "$roles/server/models"; sha256sum blobs/sha256-* manifests/registry.ollama.ai/library/qwen2.5/0.5b)
    }
    sealed_model > "$state/sealed-model.before"
    install -d -m 700 -o 45192 -g 45192 "$roles/client/tmp/coverage"
    ulimit -f 65536
    rc=0
    python3 -IB "$support/observe.py" "$roles" "$kind" "$packet" || rc=$?
    echo "$rc" > "$state/observer.exit"
    sealed_model > "$state/sealed-model.after"
    cmp "$state/sealed-model.before" "$state/sealed-model.after"
    # Export actual Go-produced files while the private mount still exists.
    python3 -IB "$support/counters.py" "$roles/client/tmp/coverage" "$native" "$rc"
    listeners=$(ss -Hltn)
    [[ -z "$listeners" ]]
    ps -eo pid,ppid,comm > "$state/processes.after"
    awk 'NR>1 {if (!(($1==1 && $3=="bash") || ($2==1 && $3=="ps"))) bad=1; n++} END {exit (bad || n!=2)}' "$state/processes.after"
    project_entries=$(ls -A -- "$roles/client/project")
    if [[ "$kind" == read ]]; then
        [[ "$project_entries" == fixture.txt && ! -L "$roles/client/project/fixture.txt" ]]
        [[ "$(stat -c '%F:%u:%a:%h' "$roles/client/project/fixture.txt")" == 'regular file:0:444:1' ]]
        cmp "$state/expected-value" "$roles/client/project/fixture.txt"
    else
        [[ -z "$project_entries" ]]
    fi
    exit "$rc"
    ;;
finish)
    unit_gone
    roles_drained
    python3 -IB - "$state" <<'PY'
from pathlib import Path
import subprocess,sys
state=Path(sys.argv[1])
for inner in state.glob('inner.*'):
    k=inner.suffix[1:]
    ns=subprocess.check_output(['lsns','-t',k,'-n','-o','NS'],text=True).split()
    def number(path):return path.read_text().strip().split('[')[1].rstrip(']')
    assert ns and number(state/('outer.'+k)) in ns and number(inner) not in ns
PY
    [[ ! -L "$roles" && "$roles" == "$state/roles" ]]
    rm -rf -- "$roles"
    test ! -e "$roles"
    ;;
*) exit 2;;
esac
