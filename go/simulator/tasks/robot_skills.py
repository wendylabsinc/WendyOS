#!/usr/bin/env python3
"""Check or install catalogued manipulation skills using their pinned Wendy projects."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

CATALOG = Path(__file__).with_name("skills.json")


def wendy_json(*args):
    binary = os.environ.get("WENDY_BIN") or "wendy"
    output = subprocess.check_output([binary, *args, "--json"], text=True, timeout=30)
    return json.loads(output)


def installed_app(skill, device):
    apps = wendy_json("device", "apps", "list", "--device", device)
    if not isinstance(apps, list) or not all(isinstance(app, dict) and app.get("name") for app in apps):
        raise ValueError("The device returned an invalid application list")
    return next((app for app in apps if app["name"] == skill["appId"]), None)


def verify_target(skill, device):
    if device != skill["hostname"] + ".local":
        raise ValueError(f"{skill['name']} requires {skill['robot']} ({skill['hostname']}.local)")
    discovery = wendy_json("discover", "--type", "lan", "--timeout", "5s")
    matches = [row for row in discovery.get("lanDevices") or []
               if row.get("hostname", "").lower().rstrip(".") == device]
    if len(matches) != 1 or matches[0].get("probeFailure") or matches[0].get("wendyLite"):
        raise ValueError(f"Could not verify a unique WendyOS agent at {device}")
    info = wendy_json("device", "info", "--read-only", "--device", device)
    reported = info.get("cpuArchitecture")
    architecture = "arm64" if reported == "aarch64" else reported
    if architecture != skill["architecture"]:
        raise ValueError(f"{device} did not report the required {skill['architecture']} architecture")


def assemble(skill, source, work):
    # The upstream assembler replaces its output. Give it a new private directory
    # and take executable sources from the pinned commit, never the user's edits.
    repo = work / skill["repository"].rsplit("/", 1)[1]
    subprocess.run(["git", "-c", "advice.detachedHead=false", "clone", "--quiet", "--no-local", "--depth", "1",
                    "--branch", skill["tag"], str(source or skill["repository"]), repo], check=True)
    revision = subprocess.check_output(["git", "-C", repo, "rev-parse", "HEAD"], text=True).strip()
    if revision != skill["commit"]:
        raise ValueError(f"{skill['tag']} does not resolve to the catalogued commit")
    if source and (source / "artifacts").is_dir():
        (repo / "artifacts").symlink_to(source / "artifacts", target_is_directory=True)
    context = work / "context"
    try:
        subprocess.run(["bash", repo / skill["assembler"], context], cwd=repo, check=True)
    except subprocess.CalledProcessError as error:
        raise ValueError(f"Assembly failed. Check the asset paths and checksums from "
                         f"{skill['assembler']} in the upstream checkout.") from error
    manifest = json.loads((context / "wendy.json").read_text())
    if (manifest.get("appId"), manifest.get("version")) != (skill["appId"], skill["version"]):
        raise ValueError("Assembled app ID or version differs from the catalogue")
    for filename in ("build.stagefile.yaml", "build.stagefile.lock.yaml"):
        if not (context / filename).is_file():
            raise ValueError(f"Missing {filename} in the assembled app")
    subprocess.run([os.environ.get("WENDY_BIN") or "wendy", "project", "validate", context], check=True)
    return context


def check_existing(skill, device, replace_version):
    verify_target(skill, device)
    current = installed_app(skill, device)
    if current and current.get("version") == skill["version"]:
        print(f"{current['name']} {current['version']} is already installed ({current.get('runningState', 'unknown')}).")
        return True
    if current:
        version = current.get("version")
        if not version or version != replace_version or current.get("runningState") != "STOPPED":
            raise ValueError(f"{device} has {skill['appId']} {version or 'unknown'} "
                             f"({current.get('runningState', 'unknown')}). To replace a stopped version, "
                             "specify its exact --replace-version.")
    elif replace_version:
        raise ValueError(f"Expected to replace {replace_version}, but {device} does not list {skill['appId']}")
    return False


def install(skill, device, context, replace_version=None):
    # Assembly can take minutes. Verify the target and stopped version again.
    if check_existing(skill, device, replace_version):
        return
    subprocess.run([os.environ.get("WENDY_BIN") or "wendy", "run", "--prefix", str(context),
                    "--device", device, "--dockerfile", "build.stagefile.yaml",
                    "--deploy", "--no-restart", "--skip-cloud-registration", "--yes"],
                   check=True, timeout=1800)
    app = installed_app(skill, device)
    if not app or app.get("version") != skill["version"] or app.get("runningState") != "STOPPED":
        raise ValueError("Deployment returned, but the device did not confirm the expected version in STOPPED state")
    print(f"Installed {skill['appId']} {skill['version']} on {device} (stopped).")


def main():
    skills = {s["id"]: s for s in json.loads(CATALOG.read_text())}
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    commands.add_parser("list", help="show supported skills and robots")
    for name in ("check", "install"):
        command = commands.add_parser(name, help="assemble and verify the app" if name == "check"
                                      else "install the verified app stopped")
        command.add_argument("skill", choices=skills)
        command.add_argument("--source", type=Path, help="local upstream checkout with the release tag and binary assets")
        if name == "install":
            command.add_argument("--replace-version", help="replace only this exact, stopped version")
            command.add_argument("--device", required=True, help="exact supported robot hostname including .local")
    args = parser.parse_args()
    if args.action == "list":
        for skill in skills.values():
            print(f"{skill['id']}  {skill['robot']} ({skill['hostname']}.local)  {skill['version']}  {skill['description']}")
        return
    skill = skills[args.skill]
    if args.action == "install" and check_existing(skill, args.device, args.replace_version):
        return
    with tempfile.TemporaryDirectory(prefix="wendy-skill-") as directory:
        context = assemble(skill, args.source.resolve() if args.source else None, Path(directory))
        if args.action == "install":
            install(skill, args.device, context, args.replace_version)
        else:
            print(f"Verified the build inputs for {skill['appId']} {skill['version']}.")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        sys.exit(str(error))
