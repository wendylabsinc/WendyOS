"""Private camera ownership checks and the bounded stable-ID viewer used by the Swift spec."""
import json
import os
from pathlib import Path
import re
import runpy
import signal
import stat
import subprocess as sp
import sys
import tempfile
import time
from itertools import groupby

HERE = Path(__file__).resolve().parent
MEDIA = runpy.run_path(str(HERE / "alsa_capture.py"))
PIXELS = runpy.run_path(str(HERE / "v4l2/pixels.py"))
ROOT = Path("/run/wendy-e2e-ip-camera")
INTENT = Path("ip-camera-login-id")
MAC = "02:70:40:00:00:02"
ADDRESS = "192.0.2.2"
STREAM = "/camera/overview"
CREDS = Path("/var/lib/wendy/camera-credentials.json")
require = MEDIA["require"]


def owner():
    def owned(path, mode):
        st = path.lstat()
        require(path.resolve(strict=True) == path and st.st_uid == 0 and st.st_mode == mode,
                "unexpected private camera fixture owner or permissions")
    owned(ROOT, stat.S_IFDIR | 0o700)
    owned(ROOT / "owner.json", stat.S_IFREG | 0o600)
    info = json.loads((ROOT / "owner.json").read_bytes())
    require(info["boot"] == Path("/proc/sys/kernel/random/boot_id").read_text().strip()
            and info["cgroup"] == Path("/proc/self/cgroup").read_text().strip()
            and re.fullmatch(r"0::/c40-ipcam-measured-[0-9]{4}", info["cgroup"]), "wrong camera owner")
    cli, agent = MEDIA["managed_target"]()
    for kind in ("mnt", "pid", "net"):
        current = Path("/proc/self/ns") / kind
        require(re.fullmatch(kind + r":\[[1-9][0-9]*\]", info["initial"][kind]), "invalid initial namespace")
        require(os.readlink(current) == info["suite"][kind] != info["initial"][kind]
                and current.samefile(Path("/proc") / str(agent) / "ns" / kind), "wrong managed namespace")
    require((Path("/proc") / str(agent) / "cgroup").read_bytes() == Path("/proc/self/cgroup").read_bytes(),
            "foreign managed Agent")
    return cli[:3], agent, info


def ip(*args):
    return json.loads(sp.check_output(["ip", "-j", *args], timeout=4))


def check_peer(info):
    # The outer owner verifies both veth ends before dropping namespace privileges.
    require(Path("/run/netns/campeer").stat().st_ino == info["peerNamespace"], "camera namespace changed")
    links = ip("-d", "link", "show")
    require({r["ifname"] for r in links} == {"lo", "camera0"}, "unexpected camera link")
    row, = [r for r in links if r["ifname"] == "camera0"]
    peer = info["link"]["source0"]
    require(row["linkinfo"]["info_kind"] == "veth" and row["address"] == "02:70:40:00:00:01"
            and "LOWER_UP" in row["flags"] and peer["mac"] == MAC and peer["ipv4"] == ADDRESS
            and (row["ifindex"], row["link_index"]) == (peer["peer"], peer["index"]), "wrong camera veth")
    iface, = ip("-4", "addr", "show", "dev", "camera0")
    require([(a["local"], a["prefixlen"]) for a in iface["addr_info"]] == [("192.0.2.1", 30)], "wrong address")
    probe = sp.run(["/tmp/bin/ffmpeg", "-nostdin", "-v", "error", "-rtsp_transport", "tcp",
                    "-i", f"rtsp://{ADDRESS}{STREAM}", "-t", "0.1", "-f", "null", "-"],
                   stdin=sp.DEVNULL, capture_output=True, timeout=8)
    require(probe.returncode > 0 and b"401 Unauthorized" in probe.stderr, "expected anonymous RTSP 401")
    neighbor, = ip("neigh", "show", "to", ADDRESS, "dev", "camera0")
    require(neighbor["dst"] == ADDRESS and neighbor["lladdr"] == MAC, "wrong camera neighbor")


def camera_record(ident):
    rows = json.loads(Path("/var/lib/wendy/cameras.json").read_bytes())
    row, = [r for r in rows if r["id"] == ident]
    require(200 <= ident <= 255 and row["mac"] == MAC and row["address"] == ADDRESS, "wrong camera identity")
    return row


def advancing_frames(data):
    size = PIXELS["WIDTH"] * PIXELS["HEIGHT"] * 3 // 2
    require(data and len(data) % size == 0, "partial or empty decoded capture")
    phases = []
    for offset in range(0, len(data), size):
        frame = data[offset:offset + size]
        for phase in range(4):
            try:
                PIXELS["decoded_receipt"](frame, phase, 0)
            except ValueError:
                continue
            phases.append(phase)
            break
        else:
            raise ValueError("unrecognized camera pixels")
    runs = [phase for phase, _ in groupby(phases)]
    require(len(runs) >= 3 and all(b == (a + 1) % 4 for a, b in zip(runs, runs[1:])),
            "expected at least two forward phase changes")
    return len(phases), runs


def view(cli, stable):
    require(stable == "ip-mac:" + MAC, "wrong stable ID")
    row = camera_record(int(INTENT.read_text()))
    require(row["streamSub"] == row["streamMain"] == STREAM
            and row["onvifAddr"] == f"http://{ADDRESS}/onvif/device_service", "wrong learned profile")
    with tempfile.TemporaryFile() as video, tempfile.TemporaryFile() as log:
        with MEDIA["child"]([*cli, "device", "camera", "view", "--stable-id", stable,
                             "--non-interactive", "--stdout"], stdin=sp.DEVNULL, stdout=video, stderr=log) as viewer:
            deadline = time.monotonic() + 15
            while not os.fstat(video.fileno()).st_size:
                MEDIA["check_signal"]()
                require(viewer.poll() is None and time.monotonic() < deadline, "no live camera bytes")
                time.sleep(.1)
            time.sleep(3)
            MEDIA["check_signal"]()
            require(viewer.poll() is None, "viewer exited before cancellation")
            viewer.send_signal(signal.SIGINT)
            status = viewer.wait(timeout=6)
        log.seek(0)
        diagnostic = log.read().lower()
        require(status in (0, -signal.SIGINT, 130) or
                (status == 1 and (b"context canceled" in diagnostic or b"context_canceled" in diagnostic)),
                "unexpected viewer exit")
        require(0 < video.tell() < 4 * 1024 * 1024, "unexpected stream length")
        video.seek(0)
        pipeline = "fdsrc fd=0 ! typefind ! h264parse ! video/x-h264,stream-format=byte-stream,alignment=au ! openh264dec ! video/x-raw,format=I420 ! fdsink fd=1 sync=false"
        decoded = sp.run(["gst-launch-1.0", "-q", *pipeline.split()], stdin=video,
                         capture_output=True, check=True, timeout=12)
        frames, phases = advancing_frames(decoded.stdout)
        print(json.dumps(dict(viewerPID=viewer.pid, frames=frames, phases=phases, viewerExit=status)))


def main(action, *args):
    cli, agent, info = owner()
    if action == "prepare":
        require(not INTENT.exists() and not INTENT.is_symlink() and
                (not CREDS.exists() or not json.loads(CREDS.read_bytes())), "camera state already in use")
        check_peer(info)
        print(json.dumps(dict(agentPID=agent, anonymousStatus=401, mac=MAC)))
    elif action == "login":
        ident = int(args[0])
        camera_record(ident)
        with INTENT.open("x") as intent:
            intent.write(str(ident))
        password = ROOT / "password"
        st = password.lstat()
        require(st.st_uid == 0 and st.st_mode == stat.S_IFREG | 0o600, "wrong credential owner")
        secret = password.read_text()
        require(bool(secret.strip()), "empty fixture login")
        os.execve(cli[0], [*cli, "device", "camera", "login", str(ident), "--user", "qualification"],
                  {**os.environ, "WENDY_CAMERA_PASSWORD": secret})
    elif action == "view":
        for sig in (signal.SIGHUP, signal.SIGTERM, signal.SIGINT):
            signal.signal(sig, MEDIA["interrupt"])
        view(cli, *args)
    elif action == "cleanup":
        if INTENT.exists():
            ident = int(INTENT.read_text())
            camera_record(ident)
            with MEDIA["child"]([*cli, "device", "camera", "forget", str(ident)], stdin=sp.DEVNULL,
                                stdout=sp.DEVNULL, stderr=sp.DEVNULL) as proc:
                require(proc.wait(timeout=12) == 0, "owned camera cleanup failed")
            require(not CREDS.exists() or MAC not in json.loads(CREDS.read_bytes()), "camera credential retained")
            INTENT.unlink()
            print(json.dumps(dict(forgetPID=proc.pid)))
    else:
        raise ValueError("unknown camera fixture operation")


if __name__ == "__main__":
    main(*sys.argv[1:])
