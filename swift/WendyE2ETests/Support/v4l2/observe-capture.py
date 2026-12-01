"""Observe shared raw and encoded camera capture through the managed local CLI and Agent."""
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import selectors
import signal
import stat
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
PX = runpy.run_path(str(HERE / "pixels.py"))
FEED = [sys.executable, "-BI", str(HERE / "v4l2-feed.py")]
GST = "/usr/bin/gst-launch-1.0"
TAGS = [(p,t) for p in range(4) for t in range(2)]
IMAGES = {tag: PX["yuyv"](*tag) for tag in TAGS}
HASHES = {hashlib.sha256(image).digest():tag for tag,image in IMAGES.items()}


def require(ok, reason):
    if not ok:
        raise RuntimeError(reason)


def tag_frame(kind, data):
    if kind == "raw":
        digest = hashlib.sha256(data).digest()
        tag = HASHES.get(digest)
        require(tag is not None and bytes(data) == IMAGES[tag], "raw bytes differ from all inputs")
        return tag, digest.hex()
    for tag in TAGS:
        # The interior of the first bar cheaply rules out most other patterns.
        if abs(data[320*40+32] - PX["lumas"](*tag)[0]) <= 20:
            try:
                return tag, PX["decoded_receipt"](data,*tag)
            except ValueError:
                pass
    raise ValueError("decoded frame differs from all inputs")


def observe(phase, readers, check_signal):
    seen = {name:{} for name in readers}
    deadline = time.monotonic() + 22
    with selectors.DefaultSelector() as selector:
        for name, (p, _) in readers.items():
            selector.register(p.stdout, selectors.EVENT_READ, name)
        while any(len(values) < 2 for values in seen.values()):
            check_signal()
            remaining = deadline-time.monotonic()
            require(remaining > 0, f"phase {phase} deadline: {seen}")
            for key, _ in selector.select(min(remaining,0.25)):
                name = key.data
                p, buf = readers[name]
                size = 153600 if name == "raw" else 115200
                part = os.read(p.stdout.fileno(), min(65536,size-len(buf)))
                require(part, f"{name} ended with {len(buf)} pending bytes in phase {phase}")
                buf.extend(part)
                if len(buf) == size:
                    (actual, toggle), receipt = tag_frame(name,buf)
                    require(actual <= phase, "observed an input that was never sent")
                    if actual == phase:
                        seen[name][toggle] = receipt
                    buf.clear()
    return seen


def drain_frames(proc, buf, kind, phase, deadline):
    size = 153600 if kind == "raw" else 115200
    with selectors.DefaultSelector() as selector:
        selector.register(proc.stdout, selectors.EVENT_READ)
        while True:
            remaining = deadline - time.monotonic()
            require(remaining > 0 and selector.select(remaining), f"{kind} stream did not end after SIGINT")
            data = os.read(proc.stdout.fileno(), size - len(buf))
            if not data:
                break
            buf.extend(data)
            if len(buf) == size:
                tag, _ = tag_frame(kind, buf)
                require(tag[0] <= phase, f"future {kind} frame at cancellation")
                buf.clear()
    require(not buf, f"truncated {kind} frame at cancellation")


def cancelled(proc, log, deadline):
    status = proc.wait(timeout=max(.01, deadline - time.monotonic()))
    log.seek(0)
    diagnostic = log.read(16385)
    require(len(diagnostic) <= 16384, "oversized viewer diagnostics")
    errors = [json.loads(line)["error"]["code"] for line in diagnostic.splitlines()
              if line.startswith(b'{"error":')]
    require((status, errors) in ((0, []), (1, ["context_canceled"])), f"unexpected viewer exit {status}: {errors}")
    return diagnostic


def producer_identity(agent):
    children = set()
    for path in Path(f"/proc/{agent}/task").glob("*/children"):
        try:
            children.update(path.read_text().split())
        except FileNotFoundError:
            continue
    matches = []
    for pid in children:
        p = Path("/proc") / pid
        try:
            if (p/"exe").samefile(GST):
                args=(p/"cmdline").read_bytes().split(b"\0")
                if b"device=/dev/video63" in args:
                    for arg in (b"v4l2src", b"tee", b"openh264enc", b"h264parse", b"fd=3"):
                        require(arg in args, f"expected native pipeline argument {arg!r}")
                    require(any(owns_video(fd) for fd in (p/"fd").iterdir()),"producer lost the capture device")
                    matches.append((pid,(p/"stat").read_text().rsplit(")",1)[1].split()[19]))
        except (FileNotFoundError, ProcessLookupError):
            continue
    require(len(matches)==1,"expected one native capture child owned by the managed Agent")
    return matches[0]


def owns_video(fd):
    try:
        info = fd.stat()
    except (ProcessLookupError,FileNotFoundError):
        return False
    return stat.S_ISCHR(info.st_mode) and info.st_rdev == Path("/dev/video63").lstat().st_rdev


def guest_idle():
    deadline = time.monotonic()+6
    while True:
        held = []
        for proc in Path("/proc").iterdir():
            if not proc.name.isdecimal(): continue
            try:
                for thread in (proc/"task").iterdir():
                    for fd in (thread/"fd").iterdir():
                        if owns_video(fd): held.append(str(fd))
            except (FileNotFoundError,ProcessLookupError):
                continue
        if not held: return
        require(time.monotonic()<deadline,f"video63 still open: {held}")
        time.sleep(.1)


def run(mode):
    require(os.uname().nodename=="lima-e2e-coverage-runtime" and os.uname().machine=="aarch64"
            and os.uname().release=="6.8.0-147-generic","wrong guest")
    journal = Path(os.environ["WENDY_E2E_V4L2_OWNER"])
    require(journal.is_absolute() and journal.resolve(strict=True) == journal and journal.name == "camera-owner.json",
            "expected absolute path to owner journal")
    parent = journal.parent.stat()
    require(parent.st_uid == 0 and stat.S_IMODE(parent.st_mode) == 0o700, "wrong journal directory owner or mode")
    info=journal.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid==0 and stat.S_IMODE(info.st_mode)==0o600,
            "expected root-owned exclusive camera journal")
    owner=json.loads(journal.read_bytes())
    label=owner["label"]
    require(re.fullmatch("WdyCam[0-9a-f]{8}",label) and
            owner["boot"]==Path("/proc/sys/kernel/random/boot_id").read_text().strip() and
            owner["moduleSHA256"]=="a7d8c0064753ec68191402778f13ce65bbaaf138abf46d0cfd1314d433e3312c"
            and owner["sysDev"]==Path("/sys/class/video4linux/video63/dev").read_text().strip(),
            "owner and live device do not match")
    require(Path("/sys/class/video4linux/video63/name").read_text().strip()==label and
            stat.S_ISCHR(Path("/dev/video63").lstat().st_mode) and
            Path("/dev/video63").lstat().st_rdev==os.makedev(*map(int,owner["sysDev"].split(":"))),
            "owned device was replaced")
    if mode=="idle":
        guest_idle()
        return
    require(mode=="capture","expected idle or capture")
    support = runpy.run_path(str(HERE.parent / "alsa_capture.py"))
    checked,agent=support["managed_target"]()
    cli=checked[:3]
    child=support["child"]
    for sig in (signal.SIGTERM,signal.SIGHUP,signal.SIGINT):
        signal.signal(sig, support["interrupt"])
    # Feed complete alternating frames continuously. Child groups and the outer private
    # PID namespace also own the producer when the scenario exits on a signal or error.
    receipts={}
    with contextlib.ExitStack() as stack:
        writer=stack.enter_context(child([*FEED,"phase-feed",label],stdin=subprocess.PIPE,stdout=subprocess.PIPE))
        stack.callback(writer.stdin.close)
        def advance(phase):
            writer.stdin.write(str(phase).encode())
            writer.stdin.flush()
        with selectors.DefaultSelector() as ready:
            ready.register(writer.stdout, selectors.EVENT_READ)
            require(ready.select(5),"writer did not publish a complete first frame")
            require(json.loads(os.read(writer.stdout.fileno(),512))=={"firstWrite":153600},"wrong first write")
        evidence={}
        for mode in ("inspect","native-probe"):
            evidence[mode]=json.loads(support["output"]([*FEED,mode,label]))
        with child([*cli, "device", "camera", "list", "--json"], stdin=subprocess.DEVNULL,
                   stdout=subprocess.PIPE) as listing:
            inventory, _ = listing.communicate(timeout=12)
            require(listing.returncode == 0, "camera inventory failed")
            rows = json.loads(inventory)
            cli_pids = {"list": listing.pid}
        require(len(rows)==1 and all(rows[0].get(k)==v for k,v in
                dict(id=63,path="/dev/video63",name=label,online=True).items()),"camera inventory differs")
        cmd=[*cli,"--json","device","camera","view","--id","63","--width","320","--height","240","--stdout","--non-interactive"]
        encoded_log = stack.enter_context(tempfile.TemporaryFile())
        readfd,writefd=os.pipe()
        with os.fdopen(readfd,"rb") as r, os.fdopen(writefd,"wb") as w:
            encoded=stack.enter_context(child(cmd,stdin=subprocess.DEVNULL,stdout=w,stderr=encoded_log))
            decoder=stack.enter_context(child([GST,"-q",*"fdsrc fd=0 ! typefind ! h264parse ! video/x-h264,stream-format=byte-stream,alignment=au ! openh264dec ! video/x-raw,format=I420 ! fdsink fd=1 sync=false".split()],
                                             stdin=r,stdout=subprocess.PIPE))
        cli_pids["encoded"] = encoded.pid
        encoded_reader={"decoded":(decoder, bytearray())}
        receipts[0]=observe(0,encoded_reader,support["check_signal"])
        identity=producer_identity(agent)
        for stage in (1,3):
            with tempfile.TemporaryFile() as log, child(cmd+["--raw"],stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=log) as raw:
                cli_pids[f"raw{stage}"] = raw.pid
                advance(stage)
                buf=bytearray()
                receipts[stage]=observe(stage,{**encoded_reader,"raw":(raw,buf)},support["check_signal"])
                require(producer_identity(agent)==identity,"native producer restarted while sharing")
                require(raw.poll() is None,"raw reader exited before cancellation")
                deadline = time.monotonic() + 4
                raw.send_signal(signal.SIGINT)
                drain_frames(raw, buf, "raw", stage, deadline)
                diagnostic = cancelled(raw, log, deadline)
                layout=b"raw frames: 320x240 YUYV, 640 bytes per line, 153600 bytes per frame"
                require(diagnostic.count(b"raw frames:")==1 and layout in diagnostic,"raw layout differs")
            if stage==1:
                advance(2)
                receipts[2]=observe(2,encoded_reader,support["check_signal"])
                require(producer_identity(agent)==identity,"capture restarted after raw cancellation")
        require(encoded.poll() is None and decoder.poll() is None and writer.poll() is None,"reader or feeder failed")
        # Keep the decoder reading until the encoded CLI has handled SIGINT and closed stdout.
        deadline = time.monotonic() + 6
        encoded.send_signal(signal.SIGINT)
        drain_frames(decoder, encoded_reader["decoded"][1], "decoded", 3, deadline)
        cancelled(encoded, encoded_log, deadline)
        require(decoder.wait(timeout=max(.01, deadline - time.monotonic())) == 0, "decoder exit failed")
        writer.stdin.close()
        require(writer.wait(timeout=3)==0,"writer exited unsuccessfully")
    support["check_signal"]()
    print(json.dumps(dict(label=label,agent=agent,cliPIDs=cli_pids,producer=identity,inventory=rows,inputABI=evidence,phases=receipts)))


if __name__=="__main__":
    run(sys.argv[1])
