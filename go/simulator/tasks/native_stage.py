"""Build the native twin matcher/search against the user's WendyOS checkout."""

import hashlib
import json
import os
import shutil
import subprocess
import tempfile
from pathlib import Path


def stage_native(wendyos, dest, *, adapter_dir=None):
    wendyos = Path(wendyos).resolve()
    dest = Path(dest).resolve()
    environment = {
        **os.environ,
        "CGO_ENABLED": "0",
        "GOOS": "linux",
        "GOARCH": "arm64",
    }
    # Hash all in-repository dependencies of the actual linked search runtime,
    # including transport/profile hooks, rather than only its matching core.
    package_dirs = subprocess.check_output(
        [
            "go", "list", "-deps", "-f",
            "{{if .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}",
            "./go/internal/twin", "./go/internal/twinrobot",
        ], cwd=wendyos, env=environment, text=True,
    ).splitlines()
    sources = sorted({
        p for directory in package_dirs if directory
        for p in Path(directory).glob("*.go") if not p.name.endswith("_test.go")
    })
    sources.extend([wendyos / "go.mod", wendyos / "go.sum"])
    files = {
        str(path.relative_to(wendyos)): hashlib.sha256(path.read_bytes()).hexdigest()
        for path in sources
    }
    adapters = sorted((Path(adapter_dir) if adapter_dir is not None else Path(__file__).with_name("native")).glob("*.go"))
    if not adapters:
        raise ValueError("Native adapter directory contains no Go source")
    adapter_files = {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in adapters}
    digest = hashlib.sha256(json.dumps(files, sort_keys=True).encode()).hexdigest()
    runtime = wendyos / "go/.runtime"
    runtime.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="g1-twin-match-", dir=runtime) as temp:
        for adapter in adapters:
            shutil.copyfile(adapter, Path(temp) / adapter.name)
        subprocess.run(
            [
                "go",
                "build",
                "-trimpath",
                "-o",
                str(dest / "native-localizer"),
                "./" + str(Path(temp).relative_to(wendyos)),
            ],
            cwd=wendyos,
            env=environment,
            check=True,
        )
    after = {
        str(path.relative_to(wendyos)): hashlib.sha256(path.read_bytes()).hexdigest()
        for path in sources
    }
    if files != after or adapter_files != {
        p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in adapters
    }:
        raise RuntimeError("Native localization source changed during compilation")
    commit = subprocess.check_output(
        ["git", "rev-parse", "HEAD"], cwd=wendyos, text=True
    ).strip()
    dirty = subprocess.check_output(
        [
            "git",
            "status",
            "--porcelain",
            "--",
            *[str(p.relative_to(wendyos)) for p in sources],
            "go.mod",
            "go.sum",
        ],
        cwd=wendyos,
        text=True,
    )
    result = {
        "implementation": "wendyos-twin-sitenav",
        "revision": digest,
        "checkout_commit": commit,
        "source_dirty": bool(dirty),
        "files": files,
        "adapter_sha256": hashlib.sha256(json.dumps(adapter_files, sort_keys=True).encode()).hexdigest(),
        "adapter_files": adapter_files,
        "binary_sha256": hashlib.sha256(
            (dest / "native-localizer").read_bytes()
        ).hexdigest(),
        "entry_points": [
            "sitenav.ExtractSurfaces",
            "sitenav.NewLayeredRoom",
            "sitenav.RegisterSurfaces",
            "sitenav.PoseTracker.Update",
            "twin.StartSearchSession (Server.search)",
            "twinrobot.NewObservationRobot",
            "twinrobot.SiteRobot.FuseLocalization",
            "twinrobot.SiteRobot.DiscoveryStep",
            "twinrobot.SiteRobot.Look",
            "twinrobot.SiteRobot.SearchReadiness",
        ],
        "scope": "Standard twin search, matching, confidence and motion controller with explicit G1 capability profile and ROS transport",
        "visual_evidence": "No calibrated visual hint is supplied",
    }
    (dest / "native_sources.json").write_text(json.dumps(result, indent=2) + "\n")
    return result
