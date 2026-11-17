"""Keep PAIR's official broker alive and expose its control API on a private socket.

Inference stays in NVIDIA's proxy. This program never handles model requests.
"""
import asyncio
import contextlib
import fcntl
import json
import os
from pathlib import Path
import signal
import socket
import stat
import sys
import time
import urllib.error
import urllib.request

SOCKET = os.environ.get("PAIR_SOCKET", "/run/pair/control.sock")
ENGINE = os.environ.get("PAIR_ENGINE", "ollama")
PORT = int(os.environ.get("PAIR_PORT", "11435"))
BINARY_DIR = Path(os.environ.get("PAIR_BIN", "/opt/pair")).resolve()
REQUIRED = (
    "ui-broker", "node-scanner", "node-info", "proxy", "engine-manager",
    "cluster-manager", "workload-manager", "job-scheduler", "errors",
    "node-settings", "manual-nodes",
)


def initialize():
    if ENGINE not in ("ollama", "llamacpp") or not 1024 <= PORT <= 65535:
        raise RuntimeError("PAIR_ENGINE must be ollama/llamacpp and PAIR_PORT 1024..65535")
    for name in REQUIRED:
        if not os.access(BINARY_DIR / ("nvpair-" + name), os.X_OK):
            raise RuntimeError(f"missing executable: nvpair-{name}")
    # Refuse a collision instead of letting upstream select another API address.
    with socket.socket() as probe:
        probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        probe.bind(("", PORT))
    base = (Path.home() / "Library/Application Support" if sys.platform == "darwin"
            else Path(os.environ.get("XDG_CONFIG_HOME", str(Path.home() / ".config"))))
    config = base / "Nvidia Corporation/Personal AI Router"
    config.mkdir(parents=True, exist_ok=True, mode=0o700)
    settings = config / "settings.json"
    if settings.exists():
        if json.loads(settings.read_text()).get("force_ports") is not False:
            raise RuntimeError("existing PAIR settings must explicitly set force_ports=false")
    else:
        settings.write_text('{"force_ports":false}\n')
        settings.chmod(0o600)
    port_file = config / ("proxy-port.json" if ENGINE == "ollama" else "llamacpp-proxy-port.json")
    if port_file.exists():
        if json.loads(port_file.read_text()).get("port") != PORT:
            raise RuntimeError("saved proxy port differs from PAIR_PORT; resolve before starting")
    else:
        port_file.write_text(json.dumps({"port": PORT}) + "\n")
        port_file.chmod(0o600)
    return config


class Broker:
    def __init__(self, process):
        self.process = process
        self.pending = {}
        self.sequence = 0

    async def read(self):
        try:
            async for line in self.process.stdout:
                message = json.loads(line)
                future = self.pending.get(message.get("id"))
                if future is not None and not future.done():
                    future.set_result(message)
        finally:
            for future in self.pending.values():
                if not future.done():
                    future.set_exception(RuntimeError("PAIR broker output closed"))

    async def call(self, method, params=None):
        self.sequence += 1
        request_id = self.sequence
        future = asyncio.get_running_loop().create_future()
        self.pending[request_id] = future
        try:
            self.process.stdin.write((json.dumps({"jsonrpc": "2.0", "id": request_id,
                                                  "method": method, "params": params or {}}) + "\n").encode())
            await self.process.stdin.drain()
            response = await asyncio.wait_for(future, 35)
            if "error" in response:
                raise RuntimeError(json.dumps(response["error"]))
            return response["result"]
        finally:
            self.pending.pop(request_id, None)

    async def health(self):
        pong = await self.call("ping")
        if pong.get("pong") is not True:
            raise RuntimeError("broker did not answer ping")
        identity = await self.call("cluster:get-node-id")
        if not identity.get("nodeUuid"):
            raise RuntimeError("cluster manager has no node identity")
        proxy = await self.call(ENGINE + "-proxy:get-status")
        if proxy.get("ready") is not True or proxy.get("port") != PORT:
            raise RuntimeError(f"proxy not ready on required port {PORT}: {proxy}")
        # The broker caches proxy readiness; also exercise the actual HTTP listener.
        def models():
            try:
                with urllib.request.urlopen(f"http://127.0.0.1:{PORT}/v1/models", timeout=5) as r:
                    data = json.load(r)
            except urllib.error.HTTPError as error:
                # An engine-free gateway with no peers is alive, not inference-ready.
                if error.code == 503 and json.load(error) == {"error": "model inventory unavailable"}:
                    return None
                raise
            if not isinstance(data.get("data"), list):
                raise RuntimeError("proxy returned an invalid model list")
            return len(data["data"])
        count = await asyncio.to_thread(models)
        return {"control_ready": True, "model_inventory_available": count is not None,
                "proxy_port": PORT, "visible_models": count,
                "node_uuid": identity["nodeUuid"], "component_version": pong.get("version")}

    async def handle(self, reader, writer):
        try:
            request = json.loads(await asyncio.wait_for(reader.readline(), 5))
            method = request["method"]
            if not isinstance(method, str):
                raise ValueError("method must be a string")
            result = (await self.health() if method == "wrapper:health" else
                      await self.call(method, request.get("params")))
            response = {"result": result}
        except Exception as error:
            response = {"error": str(error)}
        try:
            writer.write((json.dumps(response) + "\n").encode())
            await writer.drain()
        finally:
            writer.close()
            await writer.wait_closed()


async def serve():
    os.umask(0o077)
    config = initialize()
    state_lock = (config / "wrapper.lock").open("a")
    fcntl.flock(state_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    path = Path(SOCKET)
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    # Recover a stale socket only under our exclusive state lock.
    if path.exists():
        if not stat.S_ISSOCK(path.stat().st_mode):
            raise RuntimeError(f"control path is not a socket: {path}")
        with socket.socket(socket.AF_UNIX) as probe:
            try:
                probe.connect(SOCKET)
            except ConnectionRefusedError:
                path.unlink()
            else:
                raise RuntimeError(f"control socket already active: {path}")
    process = await asyncio.create_subprocess_exec(
        str(BINARY_DIR / "nvpair-ui-broker"), "--proxy-engines", ENGINE,
        "--cluster-dir", str(config / "cluster"), cwd=BINARY_DIR,
        stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE,
        start_new_session=True, limit=1024 * 1024,
    )
    broker = Broker(process)
    reader_task = asyncio.create_task(broker.read())
    stopped = asyncio.Event()
    for sig in (signal.SIGTERM, signal.SIGINT):
        asyncio.get_running_loop().add_signal_handler(sig, stopped.set)
    server = None
    health_task = None
    stop_task = asyncio.create_task(stopped.wait())
    try:
        server = await asyncio.start_unix_server(broker.handle, path=SOCKET, limit=65536)
        started = time.monotonic()
        failures = 0
        while not stopped.is_set():
            if process.returncode is not None or reader_task.done():
                raise RuntimeError(f"PAIR broker exited unexpectedly ({process.returncode})")
            try:
                health_task = asyncio.create_task(asyncio.wait_for(broker.health(), 15))
                await asyncio.wait((health_task, stop_task), return_when=asyncio.FIRST_COMPLETED)
                if stopped.is_set():
                    break
                await health_task
                failures = 0
            except Exception as error:
                print(f"PAIR health: {type(error).__name__}: {error}", file=sys.stderr, flush=True)
                if time.monotonic() - started > 60:
                    failures += 1
                    if failures >= 3:
                        raise RuntimeError("PAIR failed three health checks") from error
            with contextlib.suppress(asyncio.TimeoutError):
                await asyncio.wait_for(stopped.wait(), 10)
    finally:
        stop_task.cancel()
        if health_task:
            health_task.cancel()
            await asyncio.gather(health_task, return_exceptions=True)
        if server:
            server.close()
            await server.wait_closed()
        process.stdin.close()
        try:
            await asyncio.wait_for(process.wait(), 5)
        except asyncio.TimeoutError:
            print("PAIR did not stop on EOF; terminating its process group", file=sys.stderr)
        # Only this process group: never kill another PAIR or model service.
        with contextlib.suppress(ProcessLookupError):
            os.killpg(process.pid, signal.SIGTERM)
        # A reaped broker does not prove its descendants are gone.
        deadline = time.monotonic() + 2
        while True:
            try:
                os.killpg(process.pid, 0)
            except ProcessLookupError:
                break
            if time.monotonic() >= deadline:
                os.killpg(process.pid, signal.SIGKILL)
                break
            await asyncio.sleep(0.1)
        await process.wait()
        reader_task.cancel()
        await asyncio.gather(reader_task, return_exceptions=True)
        if server:
            path.unlink(missing_ok=True)
        state_lock.close()


def client(method, params=None):
    with socket.socket(socket.AF_UNIX) as connection:
        connection.settimeout(40)
        connection.connect(SOCKET)
        connection.sendall((json.dumps({"method": method, "params": params or {}}) + "\n").encode())
        with connection.makefile("rb") as stream:
            response = json.loads(stream.readline(1024 * 1024))
    if "error" in response:
        raise RuntimeError(response["error"])
    result = response["result"]
    # Upstream pairing failures are sometimes result objects, not RPC errors.
    if isinstance(result, dict) and result.get("state") in ("failed", "rejected", "expired", "declined"):
        raise RuntimeError(json.dumps(result))
    return result


if __name__ == "__main__":
    try:
        if sys.argv[1:] == ["serve"]:
            asyncio.run(serve())
        elif sys.argv[1:] == ["health"]:
            print(json.dumps(client("wrapper:health")))
        elif len(sys.argv) == 3 and sys.argv[1] == "rpc":
            params = json.load(sys.stdin) if not sys.stdin.isatty() else {}
            print(json.dumps(client(sys.argv[2], params)))
        else:
            raise RuntimeError("usage: pair.py serve | health | rpc METHOD (JSON params on stdin)")
    except Exception as error:
        print(f"pair: {error}", file=sys.stderr)
        sys.exit(1)
