"""Stage WendyOS's Dex3 simulator and verified assets in a new private build directory."""

import argparse
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument(
        "--wendyos", type=Path, default=Path(__file__).resolve().parents[3]
    )
    parser.add_argument(
        "--expert",
        type=Path,
        default=Path.home() / "Downloads/g1-expert-sim-replay-20260915",
    )
    parser.add_argument(
        "--runtime",
        type=Path,
        default=Path.home() / "Downloads/g1-reference-residual-runtime",
    )
    args = parser.parse_args()
    source = args.wendyos / "Examples/G1CokeDemo"
    output = args.output.resolve()
    if output.exists():
        parser.error("Choose a new build directory")
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent) as temp:
        stage = Path(temp) / "dex3"
        shutil.copytree(
            source,
            stage,
            ignore=shutil.ignore_patterns(
                ".venv", ".pytest_cache", "__pycache__", "expert", "bundle"
            ),
        )
        subprocess.run(
            [
                sys.executable,
                stage / "prepare-assets.py",
                "--expert",
                args.expert,
                "--runtime",
                args.runtime,
            ],
            check=True,
        )
        scene = stage / "coke_demo/scene.py"
        scene.rename(scene.with_name("wendy_scene.py"))
        shutil.copyfile(Path(__file__).with_name("dex3_scene.py"), scene)
        stage.rename(output)


if __name__ == "__main__":
    main()
