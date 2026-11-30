"""Prepare two independently addressable services using the existing HTTP fixture."""
import copy
import json
from pathlib import Path
import socket
import sys


def prepare_pair(project, web_port, sibling_port):
    compose = project / "compose.yml"
    config = json.loads(compose.read_text())
    services = config["services"]
    # Recheck both selected loopback addresses together before writing Compose.
    with socket.socket() as web, socket.socket() as sibling:
        web.bind(("127.0.0.1", web_port))
        sibling.bind(("127.0.0.1", sibling_port))
        ports = {"web": web_port, "sibling": sibling_port}
    services["sibling"] = copy.deepcopy(services["web"])
    for name, version in (("web", "1.0.0"), ("sibling", "sibling-v1")):
        services[name]["environment"] = {"E2E_HTTP_PORT": str(ports[name]), "E2E_HTTP_VERSION": version}
    compose.write_text(json.dumps(config))
    return ports


if __name__ == "__main__":
    prepare_pair(Path(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3]))
