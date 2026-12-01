"""Exercise the managed detector through the local public CLI and the reserved camera."""
import contextlib
import hashlib
import os
from pathlib import Path
import re
import runpy
import signal
import stat
import sys
import threading
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
from camera_episode import owned_camera_id
from camera_episode_capture import (PACKET, binding, birth, command, data, event, inventory, load,
                                    require, store)
from inference_episode import EVENT, MODEL, PHOTOS, REV, SOURCE, inputs, verify

STAGER = "1807f01131d2e011a7d8d4556ea4c320cb386014d06f6861280f4f24bf8fede7"


def clock():
    return time.clock_gettime_ns(time.CLOCK_BOOTTIME)


@contextlib.contextmanager
def photos(work, label):
    api = runpy.run_path(str(PACKET/"v4l2-feed.py"))
    refs = inputs()
    stop = threading.Event()
    cv = threading.Condition()
    wanted, written, errors = ["negative"], {}, []
    def write():
        try:
            while not stop.is_set():
                with cv:
                    phase = wanted[0]
                    stamp = clock()
                    require(os.write(fd,refs[phase]) == len(refs[phase]), "short camera write")
                    if phase not in written:
                        written[phase] = stamp
                        event(work, phase=phase, firstWriteBootNanos=stamp)
                        cv.notify_all()
                stop.wait(.1)
        except BaseException as exc:
            with cv:
                errors.append(exc)
                cv.notify_all()
    def switch(phase):
        with cv:
            if wanted[0] != phase:
                written.pop(phase,None)
            wanted[0] = phase
            require(cv.wait_for(lambda: phase in written or errors,timeout=4), "new picture timed out")
            if errors:
                raise errors[0]
            return written[phase]
    fd = api["opened"](os.O_WRONLY, label)
    try:
        os.set_blocking(fd, False)
        api["configure_output"](fd)
        thread = threading.Thread(target=write)
        thread.start()
        try:
            switch("negative")
            yield switch
        finally:
            stop.set()
            thread.join(timeout=4)
            require(not thread.is_alive(), "camera writer did not stop")
            if errors:
                raise errors[0]
    finally:
        os.close(fd)


def plan(work, name, peer):
    trigger = "peer_unused" if peer else EVENT
    config = dict(version=1,name=name,sources=[{"camera":SOURCE,"capture":{"mode":"continuous"}}],
                  capture=dict(buffer="1s" if peer else "8s",after_trigger="5s" if peer else "10s",
                               drain="0s",triggers=[{"event":trigger}]),upload={"when":"manual"},
                  export={"annotation":"none"})
    if not peer:
        config["inference"] = dict(model=MODEL,revision=REV,accelerator="cpu",labels=["person"],threshold=.9,
                                   rate=2,event=EVENT,clear_after="2s",cooldown="4s",enabled=True)
    path = work/(name+".yaml")
    store(path,config)  # JSON is a YAML document.
    r = data(work,"campaign","deploy",str(path),"--skip-cloud-registration")
    require(r["name"] == name and r["state"] == "armed" and r["revision"], "wrong deploy receipt")
    if not peer:
        actual = r["inference"]
        require(all(actual.get(k) == v for k,v in config["inference"].items()), "deployed detector differs")
    return r["revision"]


def inspect(work,name,rev,state):
    r = data(work,"campaign","inspect",name)
    require((r["name"],r["revision"],r["state"]) == (name,rev,state), "campaign identity changed")
    return r


def worker_ids(agent, project):
    script = os.fsencode(project/"worker.py")
    python = project/".venv/bin/python"
    found = []
    for proc in Path("/proc").glob("[0-9]*"):
        try:
            pid = int(proc.name)
            start = birth(pid)
            args = (proc/"cmdline").read_bytes().split(b"\0")
            if args[-3:] != [b"-u",script,b""] or not (proc/"exe").samefile(python):
                continue
            parent = pid
            while parent > 1 and parent != agent:
                parent = int(Path(f"/proc/{parent}/stat").read_text().rsplit(")",1)[1].split()[1])
            require(parent == agent and birth(pid) == start, "detector ownership changed")
            found.append((pid,start))
        except (FileNotFoundError, ProcessLookupError):
            continue
    return found


def same_process(identity):
    pid, start = identity
    try:
        return birth(pid) == start
    except (FileNotFoundError, ProcessLookupError):
        return False


def memory(work, worker, producer=None):
    pid, start = worker
    values = {}
    for line in Path(f"/proc/{pid}/status").read_text().splitlines():
        key = line.split(":",1)[0]
        if key in ("VmRSS","VmHWM"):
            values[key] = line.split(":",1)[1].strip()
    require(birth(pid) == start and set(values) == {"VmRSS","VmHWM"}, "worker changed during memory observation")
    event(work,worker=worker,producer=producer,memory=values,bootNanos=clock())


def ready(work, name, revision, owner, project):
    deadline = time.monotonic()+60
    while time.monotonic() < deadline:
        s = inspect(work,name,revision,"armed")["inference_status"]
        require(s["state"] not in ("error","failed") and not s.get("error"), f"detector failed: {s}")
        if (s["state"] == "running" and s.get("sources",{}).get(SOURCE) == "detecting" and
                s.get("accelerator",{}).get("active") == "cpu"):
            ident, = worker_ids(owner["agent"],project)
            event(work,worker=ident,status=s)
            return ident
        time.sleep(.5)
    raise TimeoutError("CPU detector never scored its camera")


def finished(work, sealed, name):
    deadline = time.monotonic()+32
    while time.monotonic() < deadline:
        final,active = inventory(work)
        ids = {r["id"] for r in final}
        require(sealed <= ids and len(ids-sealed)+len(active) <= 1 and all(r["name"] == name for r in active),
                "duplicate or foreign recording")
        if ids-sealed:
            row, = [r for r in final if r["id"] not in sealed]
            require(row["name"] == name and row["state"] == "complete" and re.fullmatch("[a-zA-Z0-9-]+",row["id"]),
                    "wrong sealed episode")
            sealed.add(row["id"])
            return row["id"]
        time.sleep(.4)
    raise TimeoutError("no complete triggered episode")


def removed(work,name,revision,force=False):
    r = data(work,"campaign","remove",name,*(["--force"] if force else []))
    require((r["name"],r["revision"]) == (name,revision), "removed wrong campaign")


def capture(work,owner,observer):
    name, peer = work.name, work.name+"-peer"
    project = Path(load(work/"project.json"))
    with photos(work,owner["label"]) as switch:
        listing = data(work,"sources","--kind","camera")
        store(work/"sources.json",listing)
        owned_camera_id(listing,owner["label"])
        peer_rev = plan(work,peer,True)
        rev = plan(work,name,False)
        worker = ready(work,name,rev,owner,project)
        producer = observer["producer_identity"](owner["agent"])
        sealed, receipts = set(), []
        for turn in range(3):
            neg = switch("negative")
            time.sleep(11)  # Fill the 8s pre-roll with negative pictures and scored frames.
            pos = switch("positive")
            ident = finished(work,sealed,name)
            receipts.append((ident,name,rev,pos,neg,False))
            require(worker_ids(owner["agent"],project) == [worker], "detector restarted during capture")
            memory(work,worker,producer)
            if turn == 1:
                r = data(work,"campaign","disarm",name)
                require(r["changed"] and inspect(work,name,rev,"disarmed")["inference_status"]["state"] == "disarmed",
                        "disarm did not complete")
                require(not worker_ids(owner["agent"],project) and not same_process(worker), "worker survived disarm")
                require(observer["producer_identity"](owner["agent"]) == producer, "disarm replaced peer producer")
                event(work,disarmedWorker=worker,survivingProducer=producer)
                inspect(work,peer,peer_rev,"armed")
                time.sleep(3)  # Exclude old predictions from the peer's one-second pre-roll.
                started = data(work,"campaign","trigger",peer,"--reason","peer-check")
                require(observer["producer_identity"](owner["agent"]) == producer, "peer capture replaced its producer")
                peer_id = finished(work,sealed,peer)
                require(started["id"] == peer_id and not worker_ids(owner["agent"],project), "unexpected disarmed worker or episode")
                receipts.append((peer_id,peer,peer_rev,pos,neg,True))
                switch("negative")
                require(data(work,"campaign","arm",name)["changed"], "rearm did not change state")
                new_worker = ready(work,name,rev,owner,project)
                require(new_worker != worker, "rearm reused the old worker identity")
                worker = new_worker
                producer = observer["producer_identity"](owner["agent"])
        removed(work,name,rev)
        require(not worker_ids(owner["agent"],project) and not same_process(worker) and observer["producer_identity"](owner["agent"]) == producer,
                "remove failed to release only the detector")
        inspect(work,peer,peer_rev,"armed")
        rows, active = inventory(work)
        require(not active and {r["id"] for r in rows} == sealed, "remove changed episode inventory")
        results = []
        store(work/"episodes.json",receipts)
        for ident,campaign,revision,pos,neg,peer_only in receipts:
            dest = work/ident
            dest.mkdir()
            store(dest/"inspected.json",data(work,"inspect",ident))
            store(dest/"download.json",data(work,"download",ident,"--output","complete",cwd=dest))
            results.append(verify(work,ident,campaign,revision,owner,pos,neg,peer_only))
        store(work/"verified.json",results)
        removed(work,peer,peer_rev)


def cleanup(work,owner,observer):
    names = {n for n in (work.name,work.name+"-peer") if (work/(n+".yaml")).is_file()}
    campaigns = data(work,"campaign","list").get("campaigns") or []
    rows, active = inventory(work)
    require(all(r["name"] in names for r in campaigns+rows+active), "foreign state at cleanup")
    for c in campaigns:
        removed(work,c["name"],c["revision"],any(r["name"] == c["name"] for r in active))
    final,active = inventory(work)
    require(not active, "recording survived owned campaign removal")
    for row in final:
        require(row["name"] in names, "unexpected episode at deletion")
        r = data(work,"delete","--force",row["id"])
        require(r["deleted"] and r["episode"]["id"] == row["id"], "wrong episode deletion")
    require(inventory(work) == ([],[]) and not data(work,"campaign","list").get("campaigns"), "cleanup inventory differs")
    require(not worker_ids(owner["agent"],Path(load(work/"project.json"))), "worker survived cleanup")
    observer["run"]("idle")
    store(work/"cleanup.json",owner)


def run(phase,name):
    require(re.fullmatch(r"e2e-infer-[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}",name),"invalid attempt")
    owner,observer = binding()
    base = Path(os.environ["WENDY_E2E_RUN_DIR"]).resolve(strict=True)
    work = base/name
    if phase == "before":
        work.mkdir(mode=0o700)
        observer["run"]("idle")
        require(inventory(work) == ([],[]) and not data(work,"campaign","list").get("campaigns"), "private baseline required")
        packet = PHOTOS.parents[1]
        stage = packet/"stage_runtime.py"
        require(packet.resolve(strict=True) == packet and packet.stat().st_uid == 0 and stat.S_IMODE(packet.stat().st_mode) == 0o700
                and not stage.is_symlink() and hashlib.sha256(stage.read_bytes()).hexdigest() == STAGER, "wrong private stager")
        source = Path(__file__).resolve().parents[3]/"go/internal/agent/inference"
        root = base/"managed-agent/config/inference"
        require(root.parent.resolve(strict=True) == root.parent and not root.exists() and not root.is_symlink(), "occupied cache")
        command(work,[sys.executable,"-BI",stage,source,root],seconds=150)
        project, = root.glob("runtime-*")
        store(work/"project.json",str(project))
        store(work/"owner.json",owner)
    else:
        require(load(work/"owner.json") == owner, "Agent or camera ownership changed")
        if phase == "capture":
            signal.alarm(240)
            capture(work,owner,observer)
        elif phase == "after":
            cleanup(work,owner,observer)
        else:
            raise ValueError(phase)


if __name__ == "__main__":
    run(*sys.argv[1:])
