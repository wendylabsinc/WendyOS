"""One wendy.json service group with an independent API and a worker that needs its backend."""
import json
from pathlib import Path
import shutil
import sys

from compose_build_args import CTR, output, require, start_ticks, task_service
from compose_pair import task_ids


ROLES = ("api", "backend", "worker")
SOURCE = Path(__file__).with_name("main.py")


def prepare(project, first_port, image):
    services = {}
    for offset, role in enumerate(ROLES):
        context = project / role
        context.mkdir()
        shutil.copyfile(SOURCE, context / "main.py")
        release = role + "-release.txt"
        if role != "backend":
            (context / release).write_text(role + "-" + project.name)
        (context / "Dockerfile").write_text(
            f"FROM {image}\nWORKDIR /app\nCOPY main.py .\nCOPY {release} release\n"
            'CMD ["sh","-ec","export E2E_HTTP_VERSION=$(cat /app/release); exec python -u main.py"]\n'
        )
        port = first_port + offset
        services[role] = {"context": role, "env": {"E2E_HTTP_PORT": str(port)},
                          "entitlements": [{"type": "network", "mode": "host"}, {"type": "http", "port": port}]}
    services["worker"]["dependsOn"] = ["backend"]
    (project / "wendy.json").write_text(json.dumps({"appId": project.name, "version": "1.0.0",
                                                   "platform": "linux", "services": services}))


def observe(project, first_port, roles):
    app = project.name
    containers = output(*CTR, "containers", "ls", "-q").splitlines()
    owned = {name for name in containers if name == app or name.startswith(app + "_")}
    require(owned == {app + "_" + role for role in roles}, f"unexpected container membership: {owned}")
    # The worker built successfully. Dependency filtering must prevent creating it
    # while the failed backend is absent, even though its image is already available.
    image_refs = set(output(*CTR, "images", "ls", "-q").splitlines())
    built = {role for role in ROLES if f"localhost:5000/{app}-{role}:latest" in image_refs}
    expected_images = {"api", "worker"} if roles == ("api",) else set(ROLES)
    require(built == expected_images, f"wrong prepared service images: {built}")
    tasks = task_ids(app, roles)
    receipts = {}
    for offset, role in enumerate(ROLES):
        port = first_port + offset
        if role not in roles:
            require(not output("ss", "-Hltn", f"sport = :{port}").strip(), f"{role} has a listener")
            continue
        pid = tasks[role]
        container = app + "_" + role
        info = json.loads(output(*CTR, "containers", "info", container))
        ref = f"localhost:5000/{app}-{role}:latest"
        require(info["ID"] == container and info["Image"] == ref
                and info["Labels"]["sh.wendy/app.id"] == app and info["Labels"]["sh.wendy/service"] == role,
                f"wrong service image or ownership for {container}")
        record = task_service(app, role, port, pid)
        root = Path(f"/proc/{pid}/root/app")
        expected = role + "-" + app
        require(record["version"] == expected and (root / "release").read_bytes() == expected.encode()
                and (root / "main.py").read_bytes() == SOURCE.read_bytes(), f"wrong payload for {container}")
        receipts[role] = dict(record, image=ref)
    require(task_ids(app, roles) == tasks and all(start_ticks(r["pid"]) == r["startTicks"] for r in receipts.values()),
            "service process changed during observation")
    print(json.dumps({"services": receipts, "built": sorted(built)}, sort_keys=True))


if __name__ == "__main__":
    action, project, start, *rest = sys.argv[1:]
    if action == "prepare":
        image, = rest
        prepare(Path(project), int(start), image)
    else:
        observe(Path(project), int(start), {"partial": ("api",), "complete": ROLES}[action])
