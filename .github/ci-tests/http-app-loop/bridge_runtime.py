"""Prepare the bridge app project and record its network and HTTP observations."""
import hashlib
import json
import os
from pathlib import Path
import runpy
import sys

net = runpy.run_path(str(Path(__file__).with_name("network_runtime.py")))
require = net["require"]
def avahi_state(app):
    key = hashlib.sha256((app + "_web").encode()).hexdigest()[:40]
    return Path("/run/wendy/avahi") / key


if __name__ == "__main__":
    action, *args = sys.argv[1:]
    if action == "removed":
        app, = args
        net["retired"](app, True, services=("web",))
        require(not os.path.lexists(avahi_state(app)), "residual private Avahi stack")
        helpers = Path(app, "avahi-processes.json")
        if helpers.exists():
            for kind, saved in json.loads(helpers.read_bytes()).items():
                try:
                    current = net["identity"](saved[0])
                except FileNotFoundError:
                    continue
                require(current != saved, f"surviving private {kind}: {current}")
        net["main"]("empty")
    else:
        raise ValueError(action)
