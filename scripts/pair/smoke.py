"""Exercise the real PAIR service bundle without downloading an engine or model.

Run only on an otherwise unused PAIR host: the real services advertise on LAN.
"""
import argparse
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time

APP = Path(__file__).with_name("pair.py")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bundle", type=Path, required=True)
    parser.add_argument("--log", type=Path, required=True)
    args = parser.parse_args()
    # Refuse to touch ports belonging to another PAIR/engine instance.
    for port in (11434, 11435, *range(14318, 14324)):
        with socket.socket() as probe:
            probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            probe.bind(("", port))
    with tempfile.TemporaryDirectory(prefix="pair-smoke-", dir="/tmp") as tmp:
        env = dict(os.environ, HOME=tmp, XDG_CONFIG_HOME=tmp + "/config",
                   PAIR_SOCKET=tmp + "/control.sock", PAIR_BIN=str(args.bundle.resolve()),
                   PAIR_ENGINE="ollama", PAIR_PORT="11435")
        args.log.parent.mkdir(parents=True, exist_ok=True)
        with args.log.open("w") as log:
            def command(*words, params=None, expected=0):
                result = subprocess.run([sys.executable, str(APP), *words], env=env,
                                        input=json.dumps(params or {}), text=True,
                                        capture_output=True, timeout=45)
                if result.returncode != expected:
                    raise RuntimeError(f"{words}: exit {result.returncode}: {result.stderr}")
                return json.loads(result.stdout) if result.stdout else None

            def start():
                process = subprocess.Popen([sys.executable, str(APP), "serve"], env=env,
                                           stdout=log, stderr=log)
                try:
                    deadline = time.monotonic() + 40
                    while time.monotonic() < deadline:
                        if process.poll() is not None:
                            raise RuntimeError(f"service exited {process.returncode}; see {args.log}")
                        try:
                            health = command("health")
                            assert health["control_ready"] is True
                            assert health["model_inventory_available"] is False
                            return process, health
                        except RuntimeError:
                            time.sleep(0.2)
                    raise RuntimeError("readiness timed out")
                except BaseException:
                    process.terminate()
                    process.wait(timeout=25)
                    raise

            process, first = start()
            try:
                command("rpc", "does-not-exist", expected=1)
                created = command("rpc", "cluster:create", params={"clusterFriendlyName": "Local smoke"})
                deadline = time.monotonic() + 5
                while command("rpc", "settings/get-cluster-id")["value"] != created["clusterId"]:
                    if time.monotonic() > deadline:
                        raise RuntimeError("cluster identity did not persist")
                    time.sleep(0.1)
            finally:
                process.terminate()
                if process.wait(timeout=25) != 0:
                    raise RuntimeError("graceful stop failed")
            assert not Path(env["PAIR_SOCKET"]).exists()
            process, second = start()
            try:
                assert first["node_uuid"] == second["node_uuid"]
                identity = command("rpc", "cluster:get-node-id")
                assert identity["clusterId"] == created["clusterId"]
                # Kill the actual broker: wrapper must fail, not report successful exit.
                entries = subprocess.check_output(["ps", "-axo", "pid=,ppid="], text=True)
                children = [int(pid) for pid, parent in (line.split() for line in entries.splitlines())
                            if int(parent) == process.pid]
                assert len(children) == 1, children
                os.kill(children[0], signal.SIGKILL)
                assert process.wait(timeout=30) != 0
            finally:
                if process.poll() is None:
                    process.terminate()
                    process.wait(timeout=25)
            assert not Path(env["PAIR_SOCKET"]).exists()
            process, _ = start()
            try:
                entries = subprocess.check_output(["ps", "-axo", "pid=,ppid="], text=True)
                broker_pid, = [int(pid) for pid, parent in (line.split() for line in entries.splitlines())
                               if int(parent) == process.pid]
                os.killpg(broker_pid, signal.SIGSTOP)
                # Ensure the periodic health RPC is waiting on the frozen broker.
                time.sleep(10.5)
                before_stop = time.monotonic()
                process.terminate()
                assert process.wait(timeout=9) == 0
                assert time.monotonic() - before_stop < 9
            finally:
                if process.poll() is None:
                    os.killpg(broker_pid, signal.SIGKILL)
                    process.terminate()
                    process.wait(timeout=15)
            for port in (11435, *range(14318, 14324)):
                with socket.socket() as probe:
                    probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                    probe.bind(("", port))
            with socket.socket() as occupied:
                occupied.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                occupied.bind(("", 11435))
                occupied.listen()
                command("serve", expected=1)
            print(json.dumps({"passed": ["real bundle control/proxy readiness", "no-model status",
                                         "RPC failure nonzero", "node and cluster persistence",
                                         "graceful stop", "broker crash nonzero and cleanup",
                                         "stop during blocked health within nine seconds",
                                         "occupied API port refused"],
                              "component_version": first["component_version"],
                              "not_tested": ["Linux container", "peer pairing", "GPU inference",
                                             "Wendy Net", "CI service identity"]}, indent=2))


if __name__ == "__main__":
    main()
