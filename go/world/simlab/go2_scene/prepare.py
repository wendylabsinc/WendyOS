"""Build a portable MuJoCo Go2 test room from Wendy's pinned simulator assets."""

import argparse
import json
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

from room import build_scene

GO2 = Path(__file__).resolve().parents[3] / "simulator/go2"


def prepare(out, assets=None, door_width=None, layout_seed=None):
    out = out.expanduser().resolve()
    if out.exists():
        raise FileExistsError(f"Choose a new output directory: {out}")
    out.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=out.parent, prefix=".go2-scene-") as temporary:
        work = Path(temporary)
        bundle = work / "assets"
        fetch = [
            sys.executable,
            str(GO2 / "tools/fetch_assets.py"),
            "--output-dir",
            str(bundle),
        ]
        if assets:
            source = assets.expanduser().resolve()
            manifest = json.loads((GO2 / "assets.lock.json").read_text())
            for entry in manifest["files"]:
                path = Path(entry["path"])
                destination = bundle / path
                destination.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(source / path, destination)
            fetch.append("--check")
        subprocess.run(fetch, check=True)

        # Keep the scene relocatable. Its meshdir and the controller's policy
        # directory are both resolved relative to scene.xml.
        scene_dir = work / "scene"
        scene_dir.mkdir()
        for source, name in (
            ("robot/assets", "assets"),
            ("policy", "policy"),
            ("licenses", "licenses"),
        ):
            (bundle / source).rename(scene_dir / name)
        shutil.copyfile(GO2 / "assets.lock.json", scene_dir / "assets.lock.json")
        shutil.copyfile(GO2 / "UPSTREAM.md", scene_dir / "licenses/UPSTREAM.md")
        build_scene(bundle / "robot/go2.xml", scene_dir / "scene.xml", door_width, layout_seed)
        scene_dir.rename(out)
    return out / "scene.xml"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--out", type=Path, required=True, help="new directory for the scene"
    )
    parser.add_argument(
        "--assets", type=Path, help="use an existing Go2 asset bundle offline"
    )
    parser.add_argument("--door-width", type=float, help="add a partition with this clear opening in metres")
    parser.add_argument("--layout-seed", type=int, help="vary box placements reproducibly")
    args = parser.parse_args()
    try:
        print(prepare(args.out, args.assets, args.door_width, args.layout_seed))
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    main()
