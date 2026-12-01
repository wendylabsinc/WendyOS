"""Observe the tutorial's adopted OCI layout and its managed containerd image."""

import gzip
import hashlib
import io
import json
from pathlib import Path
import re
import stat
import subprocess
import sys
import tarfile


def sha256(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def blob(layout, descriptor):
    digest = descriptor["digest"]
    assert re.fullmatch(r"sha256:[0-9a-f]{64}", digest), digest
    data = (layout / "blobs" / "sha256" / digest[7:]).read_bytes()
    assert sha256(data) == digest and len(data) == descriptor["size"], digest
    return data


def verify_app_tar(app_tar, source):
    with tarfile.open(fileobj=io.BytesIO(app_tar), mode="r:") as tar:
        member, = [item for item in tar if not item.isdir()]
        assert member.name == "app/app.py" and member.isfile()
        assert (member.uid, member.gid) == (0, 0)
        assert member.mode == stat.S_IMODE(source.stat().st_mode)
        payload = tar.extractfile(member).read()
        assert payload == source.read_bytes()


def native_layout(app, source):
    layout = Path.home() / ("cache-" + app) / "wendy/ocilayout" / (app + "-linux_arm64")
    state_path = layout / "state.json"
    if not state_path.is_file():
        raise RuntimeError("Fixture prerequisite missing: the build did not adopt a warm native OCI layout")
    state = json.loads(state_path.read_bytes())
    assert re.fullmatch(r"sha256:[0-9a-f]{64}", state["deps_hash"])
    index = json.loads((layout / "index.json").read_bytes())
    desc, = [item for item in index["manifests"]
             if item.get("platform", {}).get("os") == "linux"
             and item["platform"].get("architecture") == "arm64"]
    assert state["manifest_digest"] == desc["digest"]
    manifest = json.loads(blob(layout, desc))
    layers = manifest["layers"]
    positions = state["app_layer_positions"]
    assert len(layers) > 1 and positions == [len(layers) - 1], positions
    assert state["app_layer_digests"] == [layers[-1]["digest"]]
    config = json.loads(blob(layout, manifest["config"]))
    diff_ids = config["rootfs"]["diff_ids"]
    assert len(diff_ids) == len(layers)
    app_tar = gzip.decompress(blob(layout, layers[-1]))
    assert sha256(app_tar) == diff_ids[-1]
    verify_app_tar(app_tar, source)

    layout_summary = dict(
        manifest=desc["digest"],
        depsHash=state["deps_hash"],
        appLayer=layers[-1]["digest"],
        dependencies=[layer["digest"] for layer in layers[:-1]],
    )
    return layout_summary, config


def ctr(*args):
    return subprocess.check_output(["ctr", "-n", "default", *args])


def inventory_row(kind, identifier):
    rows = (line.split() for line in ctr(kind, "ls").decode().splitlines())
    match, = [row for row in rows if row and row[0] == identifier]
    return match


DECLARED_HEALTHCHECK = {
    "Test": ["CMD", "python", "-c", "import urllib.request; urllib.request.urlopen('http://localhost:8000/health')"],
    "Interval": 30_000_000_000, "Timeout": 3_000_000_000, "StartPeriod": 5_000_000_000, "Retries": 3,
}


def has_declared_healthcheck(image):
    health = image["config"].get("Healthcheck")
    return isinstance(health, dict) and all(health.get(k) == v for k, v in DECLARED_HEALTHCHECK.items())


def runtime_config(image, revision):
    cfg = image["config"]
    assert cfg["User"] == "65532" and cfg["WorkingDir"] == "/app"
    assert cfg["Cmd"] == ["python", "app.py"]
    env = cfg["Env"]
    assert [v for v in env if v.startswith("PYTHONUNBUFFERED=")] == ["PYTHONUNBUFFERED=1"]
    assert [v for v in env if v.startswith("LESSON_REVISION=")] == revision
    # Keep all runtime fields, including unknown fields and the order of existing env entries.
    # Only the tutorial's verified recipe edit is removed for comparison with the source phase.
    comparable = dict(cfg, Env=[v for v in env if v not in revision])
    return json.dumps(comparable, sort_keys=True, separators=(",", ":"), allow_nan=False)


def deployed_image(app):
    ref = "docker.io/library/" + app + ":latest"
    assert inventory_row("containers", app)[1] == ref
    device_digest = inventory_row("images", ref)[2]
    device_manifest = json.loads(ctr("content", "get", device_digest))
    device_config = json.loads(ctr("content", "get", device_manifest["config"]["digest"]))
    return device_digest, device_manifest, device_config


def runtime_identity(app, process):
    _, _, image = deployed_image(app)
    pid, start = process.split()
    assert pid.isdecimal() and start.isdecimal()
    proc = Path("/proc") / pid
    uid_line, = [line for line in (proc / "status").read_text().splitlines() if line.startswith("Uid:")]
    _, real, effective, saved, filesystem = uid_line.split()
    assert all(value.isdecimal() for value in (real, effective, saved, filesystem))
    assert (proc / "stat").read_text().rsplit(")", 1)[1].split()[19] == start
    return dict(hasDeclaredHealthcheck=has_declared_healthcheck(image), effectiveUID=int(effective))


def observe_layers(app, phase, process):
    source = Path(app) / "app.py"
    example = Path(__file__).resolve().parents[2] / "Examples/StagefileGettingStarted"
    original = (example / "app.py").read_bytes()
    expected = original if phase == "initial" else original.replace(b"Hello from Stagefile", b"Hello after an edit")
    assert source.read_bytes() == expected
    wanted = json.loads((example / "wendy.json").read_bytes())
    wanted["appId"] = app
    assert json.loads((Path(app) / "wendy.json").read_bytes()) == wanted
    assert (Path(app) / "requirements.txt").read_bytes() == (example / "requirements.txt").read_bytes()
    revision = ["LESSON_REVISION=2"] if phase == "recipe" else []
    layout, config = (None, None) if phase == "recipe" else native_layout(app, source)

    device_digest, device_manifest, device_config = deployed_image(app)
    if config is not None:
        assert device_config["rootfs"]["diff_ids"] == config["rootfs"]["diff_ids"]
        assert has_declared_healthcheck(config), "controller image lost the declared healthcheck"
        layout["runtimeConfig"] = runtime_config(config, revision)
    deployed_runtime = runtime_config(device_config, revision)
    pid, start = process.split()
    assert pid.isdecimal() and start.isdecimal()
    proc = Path("/proc") / pid
    source_on_device = proc / "root/app/app.py"
    info = source_on_device.stat()
    assert (info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode)) == (0, 0, stat.S_IMODE(source.stat().st_mode))
    assert source_on_device.read_bytes() == expected
    env = (proc / "environ").read_bytes().split(b"\x00")
    assert [v for v in env if v.startswith(b"PYTHONUNBUFFERED=")] == [b"PYTHONUNBUFFERED=1"]
    assert [v for v in env if v.startswith(b"LESSON_REVISION=")] == [v.encode() for v in revision]
    assert (proc / "stat").read_text().rsplit(")", 1)[1].split()[19] == start
    result = dict(layout=layout, deviceManifest=device_digest, payload=sha256(expected), runtimeConfig=deployed_runtime)
    return result, device_manifest, device_config


def snapshot(app, phase, process):
    result, _, image = observe_layers(app, phase, process)
    assert has_declared_healthcheck(image), "deployed image lost the declared healthcheck"
    return result


def reuse_snapshot(app, phase, process):
    result, manifest, image = observe_layers(app, phase, process)
    # The locked tutorial copies just app.py in its last filesystem layer.
    descriptor = manifest["layers"][-1]
    digest = descriptor["digest"]
    assert re.fullmatch(r"sha256:[0-9a-f]{64}", digest)
    layer = ctr("content", "get", digest)
    assert sha256(layer) == digest and len(layer) == descriptor["size"]
    contents = gzip.decompress(layer) if layer.startswith(b"\x1f\x8b") else layer
    assert sha256(contents) == image["rootfs"]["diff_ids"][-1]
    verify_app_tar(contents, Path(app) / "app.py")
    return result


if __name__ == "__main__":
    app, phase, process, *observation = sys.argv[1:]
    assert re.fullmatch(r"e2e-src-[0-9a-f-]{36}", app)
    assert phase in ("initial", "source", "recipe")
    if observation == ["identity"]:
        result = runtime_identity(app, process)
    elif observation == ["reuse"]:
        result = reuse_snapshot(app, phase, process)
    else:
        assert not observation, observation
        result = snapshot(app, phase, process)
    print(json.dumps(result))
