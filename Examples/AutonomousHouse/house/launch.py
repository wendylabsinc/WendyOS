"""Start the house and agent together; terminate both on exit."""
import argparse
import json
import os
from pathlib import Path
import secrets
import signal
import shutil
import subprocess
import time
import urllib.request


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--agent", required=True)
    parser.add_argument("--state-dir", required=True)
    parser.add_argument("--model", default=os.getenv("HOUSE_MODEL", "qwen3:4b-instruct"))
    parser.add_argument("--base-url", default=os.getenv("HOUSE_MODEL_URL", "http://127.0.0.1:11434/v1"))
    parser.add_argument("--port", type=int, default=8956)
    parser.add_argument("--peers", default=os.getenv("HOUSE_PEERS", ""))
    args = parser.parse_args()
    if not 1025 <= args.port <= 65535:
        parser.error("port must be 1025..65535")
    root = Path(args.state_dir).resolve()
    root.mkdir(parents=True, exist_ok=True)
    source = Path(__file__).resolve().parent.parent
    camera_source = source
    if source.name == "AutonomousHouse":
        camera_source = source.parent.parent / "go" / "simulator" / "g1" / "tools"
        source = source.parent.parent / "go" / "apps" / "learning"
    python_path = os.pathsep.join(filter(None, [str(source), str(camera_source), os.environ.get("PYTHONPATH", "")]))
    env = dict(os.environ, HOUSE_SIM_TOKEN=secrets.token_urlsafe(32), HOUSE_STATE_DIR=str(root), PYTHONPATH=python_path,
               WENDY_RECORDING_DESCRIPTOR=str(root / "recording.desc"))
    if not env.get("HOUSE_CAMERA_MODEL") and Path("/opt/camera-model/runtime.json").is_file():
        env["HOUSE_CAMERA_MODEL"] = "/opt/camera-model"
    children = []
    def stop(*_):
        raise KeyboardInterrupt
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    try:
        import sys
        if os.environ.get("HOUSE_ON_DEVICE") == "1":
            if not os.environ.get("WENDY_AGENT_SOCKET"):
                raise RuntimeError("admin entitlement did not provide WENDY_AGENT_SOCKET")
            shutil.copyfile("/opt/recording.desc", root / "recording.desc")
            env.update(OLLAMA_HOST="127.0.0.1:11445", OLLAMA_MODELS=str(root / "models"),
                       OLLAMA_CONTEXT_LENGTH="4096", OLLAMA_NUM_PARALLEL="1", OLLAMA_MAX_LOADED_MODELS="1",
                       OLLAMA_FLASH_ATTENTION="1", OLLAMA_KV_CACHE_TYPE="q8_0", OLLAMA_NO_CLOUD="1",
                       LLAMA_ARG_CACHE_RAM="0",
                       CUDA_CACHE_PATH=str(root / "cuda-cache"))
            builder = subprocess.Popen(["buildkitd", "--addr", env["BUILDKIT_HOST"]], env=env)
            children.append(builder)
            for _ in range(50):
                if builder.poll() is not None:
                    raise RuntimeError("app builder exited during startup")
                check = subprocess.run(["buildctl", "debug", "workers"], env=env, capture_output=True, timeout=2)
                if check.returncode == 0:
                    break
                time.sleep(.2)
            else:
                raise TimeoutError("app builder did not become ready")
            inference = subprocess.Popen(["ollama", "serve"], env=env)
            children.append(inference)
            for _ in range(100):
                if inference.poll() is not None:
                    raise RuntimeError("local inference exited during startup")
                try:
                    with urllib.request.urlopen("http://127.0.0.1:11445/api/tags", timeout=.2):
                        break
                except OSError:
                    time.sleep(.1)
            else:
                raise TimeoutError("local inference did not become ready")
            available = subprocess.run(["ollama", "show", args.model], env=env, capture_output=True, timeout=10)
            if available.returncode != 0:
                subprocess.run(["ollama", "pull", args.model], env=env, check=True, timeout=600)
            settings = json.dumps({"model": "wendy-house", "from": args.model,
                                   "parameters": {"temperature": .2, "num_gpu": 99}, "stream": False}).encode()
            request = urllib.request.Request("http://127.0.0.1:11445/api/create", data=settings,
                                             headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(request, timeout=30) as response:
                json.load(response)
            args.model = "wendy-house"
        physics = subprocess.Popen([sys.executable, "-m", "house.server", "--port", str(args.port - 1)], env=env)
        children.append(physics)
        for _ in range(100):
            if physics.poll() is not None:
                raise RuntimeError("house physics exited during startup")
            try:
                request = urllib.request.Request(f"http://127.0.0.1:{args.port - 1}/state", headers={"Authorization": "Bearer " + env["HOUSE_SIM_TOKEN"]})
                with urllib.request.urlopen(request, timeout=.2) as response:
                    json.load(response)
                break
            except OSError:
                time.sleep(.1)
        else:
            raise TimeoutError("house physics did not become ready")
        agent_command = [args.agent, "--model", args.model, "--base-url", args.base_url,
            "--state-dir", str(root), "--listen", f"127.0.0.1:{args.port}",
            "--simulator", f"http://127.0.0.1:{args.port - 1}"]
        if args.peers:
            agent_command += ["--peers", args.peers]
        agent = subprocess.Popen(agent_command, env=env)
        children.append(agent)
        while all(child.poll() is None for child in children):
            time.sleep(.25)
        raise RuntimeError("a demo service exited; stopping the other service")
    except KeyboardInterrupt:
        pass
    finally:
        for child in reversed(children):
            if child.poll() is None:
                child.terminate()
            try:
                child.wait(timeout=10)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait()


if __name__ == "__main__":
    main()
