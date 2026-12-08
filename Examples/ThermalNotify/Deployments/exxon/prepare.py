#!/usr/bin/env python3
"""Create a self-contained local build context. Never connects or deploys."""
from pathlib import Path
import shutil
import sys


def prepare(destination):
    profile = Path(__file__).resolve().parent
    project = profile.parent.parent
    destination = Path(destination).resolve()
    destination.mkdir(parents=True, exist_ok=False)
    for name in ("Package.swift", "Package.resolved", "Sources", "Tests", "Tools"):
        source = project / name
        if source.is_dir():
            shutil.copytree(source, destination / name, ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
        else:
            shutil.copy2(source, destination / name)
    for name in ("Dockerfile", "wendy.json", "campaign.yaml"):
        shutil.copy2(profile / name, destination / name)
    print(destination)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit("Usage: prepare.py NEW_OUTPUT_DIRECTORY")
    prepare(sys.argv[1])
