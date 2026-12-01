"""Qualification tool for one exclusive 0.15.4 node on the dedicated arm64 Linux guest.

feed reads one complete 320x240 YUYV image per write from stdin. inspect queries the
capture side while the writer holds OUTPUT. Neither mode creates or removes a node.
"""
import fcntl
import errno
import json
import os
from pathlib import Path
import re
import select
import signal
import time
import runpy
import stat
import struct
import sys

WIDTH, HEIGHT = 320, 240
FRAME = WIDTH * HEIGHT * 2
YUYV = int.from_bytes(b"YUYV", "little")
QUERYCAP, ENUM_FMT, ENUM_SIZE, S_FMT = 0x80685600, 0xC0405602, 0xC02C564A, 0xC0D05605


def require(ok, msg):
    if not ok:
        raise RuntimeError(msg)


def opened(mode, label):
    un = os.uname()
    require((un.nodename,un.release,un.machine) ==
            ("lima-e2e-coverage-runtime","6.8.0-151-generic","aarch64"), "wrong guest")
    require(Path("/sys/module/v4l2loopback/version").read_text().strip() == "0.15.4", "wrong driver version")
    require(re.fullmatch("WdyCam[0-9a-f]{8}",label), "expected unique owner label")
    sysfs = Path("/sys/class/video4linux/video63")
    require(sorted(p.name for p in sysfs.parent.iterdir()) == ["video63"], "unexpected video devices")
    require((sysfs / "name").read_text().strip() == label, "foreign node")
    major,minor=map(int,(sysfs / "dev").read_text().split(":"))
    require(major == 81 and (Path("/sys/dev/char") / f"{major}:{minor}").resolve(strict=True)
            == sysfs.resolve(strict=True), "foreign V4L2 identity")
    device = Path("/dev/video63")
    st=device.lstat()
    require(stat.S_ISCHR(st.st_mode) and st.st_rdev==os.makedev(major,minor),"node identity differs")
    fd=os.open(device,mode|os.O_CLOEXEC|os.O_NOFOLLOW)
    try:
        actual=os.fstat(fd)
        require(st.st_ino==actual.st_ino and st.st_rdev==actual.st_rdev, "node changed")
        cap=bytearray(104)
        fcntl.ioctl(fd,QUERYCAP,cap)
        require(cap[:16].split(b"\0")[0]==b"v4l2 loopback" and cap[16:48].split(b"\0")[0]==label.encode(),
                "wrong driver/card")
        require(cap[48:80].split(b"\0")[0] == b"platform:v4l2loopback-063", "unexpected bus identity")
        caps,devcaps=struct.unpack_from("<II",cap,84)
        effective=devcaps if caps & 0x80000000 else caps
        direction=2 if mode==os.O_WRONLY else 1
        require(effective & 3 == direction, "expected exclusive OUTPUT/CAPTURE for this phase")
        return fd
    except BaseException:
        os.close(fd)
        raise


def qualify(fd):
    formats=[]
    for index in range(65):
        value=bytearray(64)
        struct.pack_into("<II",value,0,index,1)
        try: fcntl.ioctl(fd,ENUM_FMT,value)
        except OSError as e:
            if e.errno==errno.EINVAL: break
            raise
        formats.append(bytes(value[44:48]))
    require(formats==[b"YUYV"],f"producer must expose only YUYV; reported {formats}")
    size=bytearray(44)
    struct.pack_into("<II",size,0,0,YUYV)
    fcntl.ioctl(fd,ENUM_SIZE,size)
    require(struct.unpack_from("<III",size,8)==(1,WIDTH,HEIGHT),"need discrete 320x240")
    print(json.dumps(dict(fourcc="YUYV",width=WIDTH,height=HEIGHT,discrete=True)),flush=True)


def h264_probe(fd):
    # The Agent requests native H.264 on an O_RDWR capture descriptor. Only
    # EINVAL or a successful change away from H.264 selects its GStreamer path.
    fmt = bytearray(208)
    struct.pack_into("<I", fmt, 0, 1)
    struct.pack_into("<4I", fmt, 8, WIDTH, HEIGHT, int.from_bytes(b"H264", "little"), 1)
    try:
        fcntl.ioctl(fd, S_FMT, fmt)
    except OSError as exc:
        if exc.errno != errno.EINVAL:
            raise
        result = "EINVAL"
    else:
        require(struct.unpack_from("<6I", fmt, 8) == (WIDTH, HEIGHT, YUYV, 1, WIDTH*2, FRAME),
                "H.264 probe did not preserve the writer's exact YUYV layout")
        result = "normalized to YUYV"
    print(json.dumps({"nativeH264S_FMT": result}), flush=True)


def configure_output(fd):
    fmt=bytearray(208)
    struct.pack_into("<I",fmt,0,2)   # VIDEO_OUTPUT, 64-bit aligned union at offset 8
    struct.pack_into("<6I",fmt,8,WIDTH,HEIGHT,YUYV,1,WIDTH*2,FRAME)
    fcntl.ioctl(fd,S_FMT,fmt)
    require(struct.unpack_from("<6I",fmt,8)==(WIDTH,HEIGHT,YUYV,1,WIDTH*2,FRAME),
            "driver adjusted output format, stride or frame size")


def feed(fd):
    configure_output(fd)
    frames=0
    while True:
        frame=sys.stdin.buffer.read(FRAME)
        if not frame: break
        require(len(frame)==FRAME,"partial input image")
        require(os.write(fd,frame)==FRAME,"short V4L2 output write")
        frames+=1
        if frames == 1:
            print(json.dumps({"firstWrite":FRAME}),flush=True)
    require(frames>0,"no input images")
    print(json.dumps(dict(written=frames)),flush=True)


def phased_feed(fd):
    configure_output(fd)
    image = runpy.run_path(str(Path(__file__).with_name("pixels.py")))["yuyv"]
    phase = toggle = count = 0
    due = time.monotonic()
    while True:
        delay = max(0, due - time.monotonic())
        if select.select([0], [], [], delay)[0]:
            command = os.read(0, 1)
            if not command:
                break
            require(phase < 3 and command == str(phase + 1).encode(), "wrong feeder phase transition")
            phase += 1
            toggle = 0
        if time.monotonic() >= due:
            require(os.write(fd, image(phase, toggle)) == FRAME, "short V4L2 output write")
            toggle ^= 1
            count += 1
            if count == 1:
                print(json.dumps({"firstWrite":FRAME}), flush=True)
            due = time.monotonic() + 0.1
    require(phase == 3, "writer ended before the last requested phase")


if __name__ == "__main__":
    mode,label=sys.argv[1:]
    require(mode in ("inspect","feed","native-probe","phase-feed"),"expected inspect, feed or native-probe")
    signal.alarm(140 if mode in ("feed","phase-feed") else 5)
    fd=opened({"phase-feed":os.O_WRONLY, "feed":os.O_WRONLY, "inspect":os.O_RDONLY, "native-probe":os.O_RDWR}[mode],label)
    try:
        {"phase-feed":phased_feed, "feed":feed, "inspect":qualify, "native-probe":h264_probe}[mode](fd)
    finally:
        os.close(fd)
