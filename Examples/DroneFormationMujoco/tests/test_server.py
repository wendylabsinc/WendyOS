import json
import signal
import threading
import urllib.error
import urllib.request

import pytest

from drone_formation import server
from drone_formation.simulation import Simulation


def test_server_contract_matches_wendy_json():
    config = json.loads((server.STATIC_ROOT.parents[1] / "wendy.json").read_text())
    ports = {e.get("port") for e in config["entitlements"] if e["type"] == "http"}
    assert server.PORT == 8879
    assert ports == {8879}
    assert config["readiness"]["tcpSocket"]["port"] == 8879
    for name, _ in server.STATIC_FILES.values():
        assert (server.STATIC_ROOT / name).is_file(), name


def test_scene_state_and_health_round_trip():
    simulation = Simulation()
    simulation.run_headless(0.1)
    httpd = server.DemoServer(("127.0.0.1", 0), simulation)
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()
    base = f"http://127.0.0.1:{httpd.server_address[1]}"
    try:
        health = json.loads(urllib.request.urlopen(f"{base}/api/health", timeout=5).read())
        assert health["ready"] is True
        assert health["drones"] == 12
        scene = json.loads(urllib.request.urlopen(f"{base}/api/scene", timeout=5).read())
        rotors = sorted(part["rotor"] for part in scene["parts"] if "rotor" in part)
        assert rotors == [0, 1, 2, 3]
        state = json.loads(urllib.request.urlopen(f"{base}/api/state", timeout=5).read())
        assert len(state["positions"]) == 36
        assert len(state["quaternions"]) == 48
        assert len(state["rotors"]) == 48
        assert state["wind"]["pattern"] == "Calm"
        page = urllib.request.urlopen(f"{base}/", timeout=5).read().decode()
        assert "viewer.js" in page
    finally:
        httpd.stopping.set()
        httpd.shutdown()
        httpd.server_close()


def test_local_viewer_owns_one_external_client_and_stop_requests_landing(tmp_path, monkeypatch):
    calls = []

    class Process:
        returncode = None

        def __init__(self, arguments, **options):
            calls.append((arguments, options, self))
            self.signals = []

        def poll(self):
            return self.returncode

        def send_signal(self, value):
            self.signals.append(value)

        def wait(self, timeout):
            self.returncode = 0
            return 0

    monkeypatch.setattr(server.subprocess, "Popen", Process)
    simulation = Simulation(mavlink_bind=("127.0.0.1", 0))
    simulation.run_headless(.02)
    httpd = server.DemoServer(("127.0.0.1", 0), simulation)
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()
    base = f"http://127.0.0.1:{httpd.server_address[1]}"

    def post(action, *, origin=base, host=None, payload=None, raw=None):
        headers = {"Content-Type": "application/json", "Origin": origin}
        if host is not None:
            headers["Host"] = host
        request = urllib.request.Request(base+"/api/mavlink/"+action,
            data=raw if raw is not None else json.dumps({} if payload is None else payload).encode(), headers=headers, method="POST")
        return json.loads(urllib.request.urlopen(request, timeout=5).read())

    try:
        for action in ("start", "stop"):
            with pytest.raises(urllib.error.HTTPError) as error:
                post(action, origin="https://unrelated.example")
            assert error.value.code == 403
        with pytest.raises(urllib.error.HTTPError) as error:
            post("start", host="rebound.example")
        assert error.value.code == 403 and not calls
        with pytest.raises(urllib.error.HTTPError) as error:
            post("start", payload={"command": "anything"})
        assert error.value.code == 409 and not calls
        for invalid in (b"[]", b"null", b"false", b"4", b'"start"', b"{", b"{}"*100):
            with pytest.raises(urllib.error.HTTPError) as error:
                post("start", raw=invalid)
            assert error.value.code == 409 and not calls
        assert post("start")["running"]
        initial_epoch = simulation.epoch
        argv, options, process = calls[0]
        assert argv[0] == server.sys.executable
        assert argv[1].endswith("tools/mavlink_swarm_demo.py")
        assert argv[2:6] == ["--port", str(simulation.mavlink.address[1]), "--seconds", "30"]
        assert not options.get("shell", False)
        with pytest.raises(urllib.error.HTTPError) as error:
            post("start")
        assert error.value.code == 409
        assert len(calls) == 1 and simulation.epoch == initial_epoch
        with pytest.raises(urllib.error.HTTPError) as error:
            post("stop", origin="null")
        assert error.value.code == 403 and not process.signals
        assert post("stop")["stopping"]
        assert post("stop")["stopping"]
        assert process.signals == [signal.SIGINT]
        process.returncode = 0
        httpd.swarm_demo.report.write_text(json.dumps({"result": "stopped", "cleanup": "landing confirmed", "samples": []}))
        status = json.loads(urllib.request.urlopen(base+"/api/status", timeout=5).read())
        assert not status["swarmDemo"]["running"]
        assert status["swarmDemo"]["report"]["cleanup"] == "landing confirmed"
        with pytest.raises(urllib.error.HTTPError) as error:
            post("stop")
        assert error.value.code == 409
        for invalid_report in ("[]", "null", '{"result": NaN}', "x"*(1024*1024+1)):
            httpd.swarm_demo.report.write_text(invalid_report)
            status = json.loads(urllib.request.urlopen(base+"/api/status", timeout=5).read())
            assert status["ready"] and status["swarmDemo"]["report"]["result"] == "failed"

        def fail_launch(*args, **kwargs):
            raise OSError("process launch unavailable")

        monkeypatch.setattr(server.subprocess, "Popen", fail_launch)
        with pytest.raises(urllib.error.HTTPError) as error:
            post("start")
        assert error.value.code == 503
        assert json.load(error.value)["error"] == "Could not launch the swarm controller"
        assert httpd.swarm_demo.log is None
        assert not any(v.armed for v in simulation.mavlink.vehicles)
    finally:
        httpd.stopping.set()
        httpd.shutdown()
        httpd.server_close()
        simulation.close()
