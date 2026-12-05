"""Identify one dynamic node under the camera owner's existing 0.15.4 module."""
import fcntl
import json
import os
from pathlib import Path
import re
import stat
import struct
import sys
import time

OWNER = Path("/root/wendy-camera-0001/attempt")
CONTROL = Path("/dev/v4l2loopback")
SYS = Path("/sys/class/video4linux")
KO = "ea0cfa81ed5b3b823b3388b8134a6cef15838a094b0281df13ae9bc96fa39b47"
CFG = struct.Struct("<ii32sIIIIiiii")
VERSION, ADD, REMOVE, QUERY = 0x80047e00, 0x40487e01, 0x40047e02, 0xc0487e03


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def identity(path, syspath, major):
    st = path.lstat()
    require(stat.S_ISCHR(st.st_mode) and st.st_uid == 0 and os.major(st.st_rdev) == major,
            f"foreign character device {path}")
    dev = f"{major}:{os.minor(st.st_rdev)}"
    require((syspath / "dev").read_text().strip() == dev and
            (Path("/sys/dev/char") / dev).resolve(strict=True) == syspath.resolve(strict=True), dev)
    return dict(dev=dev, device=st.st_dev, inode=st.st_ino, sysPath=str(syspath.resolve(strict=True)))


def owner():
    for path in (OWNER, OWNER / "devices", OWNER / "camera-owner.json"):
        require(path.resolve(strict=True) == path and path.stat().st_uid == 0 and
                not path.stat().st_mode & 0o022, f"untrusted receipt {path}")
    receipt = json.loads((OWNER / "camera-owner.json").read_text())
    dev = json.loads((OWNER / "devices").read_text())
    require(receipt["boot"] == Path("/proc/sys/kernel/random/boot_id").read_text().strip()
            and receipt["moduleSHA256"] == KO and re.fullmatch(r"WdyCam[0-9a-f]{8}", receipt["label"])
            and (SYS / "video63/name").read_text().strip() == receipt["label"]
            and Path("/sys/module/v4l2loopback/version").read_text().strip() == "0.15.4"
            and Path("/sys/module/v4l2loopback/srcversion").read_text().strip() == "97065D78C499108810AE537"
            and identity(Path("/dev/video63"), SYS / "video63", 81) == dev["video"]
            and identity(CONTROL, Path("/sys/class/misc/v4l2loopback"), 10) == dev["control"],
            "wrong module owner, boot or sentinel")
    return receipt


def registered():
    return sorted(p.name for p in SYS.iterdir())


def validate_initial():
    binding = owner()
    require(registered() == ["video63"] and
            sorted(p.name for p in Path("/dev").glob("video*")) == ["video63"], "occupied video inventory")
    return binding


def config(nr, label=b""):
    require(128 <= nr <= 199 and len(label) < 32, "invalid dynamic video number or label")
    return bytearray(CFG.pack(nr, 0, label, 0, 0, 0, 0, 0, 8, 0, 0))


def verify_node(fd, nr, label):
    path = Path(f"/dev/video{nr}")
    sys = SYS / path.name
    cfg = config(nr)
    fcntl.ioctl(fd, QUERY, cfg)
    values = CFG.unpack(cfg)
    require(values[0] == nr and values[2].split(b"\0")[0] == label.encode() and values[-1] == 0
            and (sys / "name").read_text().strip() == label, "foreign or nonexclusive dynamic node")
    return identity(path, sys, 81)


def open_control(binding):
    require(owner() == binding, "camera owner changed")
    fd = os.open(CONTROL, os.O_RDWR | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        s = os.fstat(fd)
        wanted = json.loads((OWNER / "devices").read_text())["control"]
        require((s.st_dev, s.st_ino, os.major(s.st_rdev), os.minor(s.st_rdev)) ==
                (wanted["device"], wanted["inode"], *map(int, wanted["dev"].split(":"))), "control replaced")
        version = bytearray(4)
        fcntl.ioctl(fd, VERSION, version)
        require(struct.unpack("<I", version)[0] == 0x000f04, "unexpected control ABI")
        return fd
    except BaseException:
        os.close(fd)
        raise


def remove(fd, nr, label, original):
    require(verify_node(fd, nr, label) == original, "dynamic device replaced")
    # Driver returns EBUSY if any opener survives. Never evict a consumer.
    fcntl.ioctl(fd, REMOVE, nr)
    deadline = time.monotonic() + 5
    while os.path.lexists(f"/dev/video{nr}") or os.path.lexists(SYS / f"video{nr}"):
        require(time.monotonic() < deadline, "dynamic device did not disappear")
        time.sleep(.05)
    validate_initial()


if __name__ == "__main__":
    if len(sys.argv) == 1:
        result = validate_initial()
    else:
        action, binding, nr, topic = sys.argv[1:]
        require(action == "verify-node", "unknown loopback action")
        fd = open_control(json.loads(Path(binding).read_bytes()))
        try:
            result = verify_node(fd, int(nr), "ROS 2 " + topic)
        finally:
            os.close(fd)
    print(json.dumps(result, indent=2), end="")
