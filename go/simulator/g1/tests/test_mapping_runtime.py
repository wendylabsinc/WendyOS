"""Passive mapping and HTTP snapshots using an asset-free stationary sensor rig."""

import base64
from contextlib import contextmanager
import http.client
from http.server import ThreadingHTTPServer
import io
import json
import threading
import time

import mujoco
import numpy as np
from PIL import Image
import pytest

from g1_sim import background_mapping, mapping_runtime
from g1_sim import runtime as runtime_module
from g1_sim.data_capture import fixture_runtime
from g1_sim.map_store import MapStore
from g1_sim.mapping_runtime import MeasuredSampler
from g1_sim.server import Handler


def wait_until(predicate, timeout=5.):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(.01)
    raise AssertionError("mapping worker did not reach expected state")


class StationarySimulation:
    """Advance only the fixture clock; no policy, actuator, or G1 asset loading."""

    def __init__(self):
        fixture = fixture_runtime().sim
        self.model, self.data = fixture.model, fixture.data
        # A nonzero world placement proves that the published map starts at
        # its measured local origin, rather than exposing simulator XY.
        self.data.mocap_pos[0, :2] = [1.25, -.75]
        mujoco.mj_forward(self.model, self.data)
        self.epoch, self.mode = fixture.epoch, fixture.mode
        self._steps, self.decimation = 0, 1
        self.control_calls = []

    def step(self):
        if self.mode != "paused":
            self.data.time += .002
            self._steps += 1

    def pause(self):
        self.mode = "paused"

    def command_velocity(self, *args, **kwargs):
        self.control_calls.append((args, kwargs))
        raise AssertionError("passive mapping must not command motion")

    def arm(self):
        raise AssertionError("passive mapping must not obtain control")

    def reset(self):
        raise AssertionError("passive mapping must not reset the world")


class Recorder:
    instances = []
    close_result = None

    def __init__(self, *args, **kwargs):
        self.rows = []
        self.closed = False
        self.owner = threading.get_ident()
        self.instances.append(self)

    def submit(self, kind, payload, stamp, epoch=0):
        assert threading.get_ident() == self.owner
        identity = f"fixture/{len(self.rows)}"
        self.rows.append((identity, kind, payload, stamp, epoch))
        return identity

    @property
    def status(self):
        return {"state": "closed" if self.closed else "running", "committed": len(self.rows),
                "pending": 0, "worker_alive": not self.closed}

    def close(self, timeout=5.):
        assert threading.get_ident() == self.owner
        self.closed = True
        return dict(self.close_result) if self.close_result is not None else self.status


@contextmanager
def endpoint(runtime):
    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    server.runtime = runtime
    thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": .01}, daemon=True)
    thread.start()

    def request(method="GET"):
        connection = http.client.HTTPConnection("127.0.0.1", server.server_port, timeout=3.)
        try:
            connection.request(method, "/api/mapping", body="{}" if method == "POST" else None)
            response = connection.getresponse()
            return response.status, json.loads(response.read()), dict(response.getheaders())
        finally:
            connection.close()

    try:
        yield request
    finally:
        server.shutdown()
        thread.join(2.)
        server.server_close()


def make_runtime(monkeypatch, tmp_path, *, mapping=True):
    for key in ("G1_DATA_CAPTURE_DIR", "WENDY_DATA_STREAM_DIR", "G1_MAPPING_RECORDER", "G1_MAPPING_RECORD_STORE"):
        monkeypatch.delenv(key, raising=False)
    monkeypatch.setenv("G1_BACKGROUND_MAP_DIR", str(tmp_path / "mapping") if mapping else "")

    def forbidden(*args, **kwargs):
        raise AssertionError("test must not instantiate the G1 simulation or load its assets")

    monkeypatch.setattr(runtime_module, "Simulation", forbidden)
    simulation = StationarySimulation()
    runtime = runtime_module.Runtime(render=False, simulation=simulation)
    runtime.sensor_settings["camera_enabled"] = False
    return runtime


@pytest.mark.parametrize("pending_on_close", [False, True])
def test_worker_and_read_only_http_keep_sqlite_on_worker_and_preserve_shutdown(monkeypatch, tmp_path, pending_on_close):
    owners, reads, closes = [], [], []
    uncertain = threading.Event()
    original_capture = MeasuredSampler.capture

    def capture_with_uncertainty(self, runtime):
        observation = original_capture(self, runtime)
        if observation is not None and uncertain.is_set():
            observation["odometry_uncertainty_m"] = 1.
        return observation

    class ThreadCheckedStore(MapStore):
        def __init__(self, *args, **kwargs):
            self.owner = threading.get_ident()
            owners.append(self.owner)
            super().__init__(*args, **kwargs)

        def snapshot(self, *args, **kwargs):
            reads.append(threading.get_ident())
            assert reads[-1] == self.owner, "HTTP thread accessed live SQLite"
            return super().snapshot(*args, **kwargs)

        def close(self):
            closes.append(threading.get_ident())
            assert closes[-1] == self.owner
            return super().close()

    monkeypatch.setattr(background_mapping, "MapStore", ThreadCheckedStore)
    monkeypatch.setattr(mapping_runtime, "LiveRecorder", Recorder)
    monkeypatch.setattr(MeasuredSampler, "capture", capture_with_uncertainty)
    monkeypatch.setattr(Recorder, "instances", [])
    deferred = {"state": "closing", "pending": 2, "committed": 1, "worker_alive": True}
    monkeypatch.setattr(Recorder, "close_result", deferred if pending_on_close else None)
    runtime = make_runtime(monkeypatch, tmp_path)
    before_position = runtime.sim.data.mocap_pos.copy()
    before_orientation = runtime.sim.data.mocap_quat.copy()
    runtime.start()
    try:
        with endpoint(runtime) as request:
            wait_until(lambda: runtime.background_mapping.snapshot()["map"] is not None)
            wait_until(lambda: runtime.background_mapping.result["observations"] >= 2)
            for _ in range(3):
                code, payload, headers = request()
                assert code == 200 and payload["map"]["state"] == "provisional"
                assert payload["status"]["last_error"] is None
                assert headers["Cache-Control"] == "no-store"
                pose = payload["status"]["map_pose"]
                localization = payload["status"]["localization"]
                assert pose["room_id"] == payload["map"]["room_id"]
                np.testing.assert_allclose([pose["x_m"], pose["y_m"], pose["yaw_rad"]], [0., 0., 0.], atol=.01)
                np.testing.assert_allclose(localization["local_pose"], [pose["x_m"], pose["y_m"], pose["yaw_rad"]])
                assert localization["local_trusted"] and localization["structure_points"] > 0
                assert {"residual", "coverage", "anchor_support", "reason"}.issubset(localization)
                evidence = next(row for row in Recorder.instances[0].rows if row[0] == pose["capture_id"])
                assert evidence[1] == "observation"
                assert pose["simulation_ns"] == evidence[3]
                assert pose["clock_scope"] == evidence[2]["capture_clock_scope"]
                assert pose["body_height_m"] == evidence[2]["body_height_m"]
                prediction = next(row for row in Recorder.instances[0].rows
                                  if row[1] == "localization" and row[2]["evidence_capture_id"] == pose["capture_id"])
                assert prediction[2]["algorithm"] == "measured-structure-icp-v1"
                assert prediction[3:] == evidence[3:]
            first = next(row for row in Recorder.instances[0].rows if row[1] == "localization")
            np.testing.assert_array_equal(first[2]["local_pose"], np.zeros(3))
            assert request("POST")[0] == 404
            assert owners and set(reads) == {owners[0]} and owners[0] != threading.get_ident()
            snapshot = runtime.background_mapping.snapshot()
            snapshot["map"]["provenance"]["client_mutation"] = True
            snapshot["map"]["furniture"].append([99., 99., 99.])
            snapshot["status"]["map_pose"]["x_m"] = 999.
            snapshot["status"]["localization"]["local_pose"][0] = 999.
            snapshot["status"]["recording"]["pending"] = 999
            copied_status = runtime.background_mapping.snapshot()["status"]
            assert copied_status["map_pose"]["x_m"] != 999.
            assert copied_status["localization"]["local_pose"][0] != 999.
            assert copied_status["recording"]["pending"] != 999
            fresh = runtime.background_mapping.snapshot()["map"]
            assert "client_mutation" not in fresh["provenance"]
            assert [99., 99., 99.] not in fresh["furniture"]
            assert runtime.sim.control_calls == []
            np.testing.assert_array_equal(runtime.sim.data.mocap_pos, before_position)
            np.testing.assert_array_equal(runtime.sim.data.mocap_quat, before_orientation)
            assert runtime.sim.model.nu == 0 and runtime.physics_steps > 0
            assert not runtime.errors
            if not pending_on_close:
                uncertain.set()
                wait_until(lambda: runtime.background_mapping.result["state"] == "uncertain")
                code, ambiguous, _ = request()
                assert code == 200 and ambiguous["status"]["map_pose"] is None
                assert ambiguous["status"]["localization"] is None
                assert "uncertainty" in ambiguous["status"]["last_error"]
                assert ambiguous["map"]["revision"] == fresh["revision"]
            runtime.close()
            assert all(not thread.is_alive() for thread in runtime.threads)
            assert closes == owners
            code, stopped, _ = request()
            assert code == 200 and stopped["status"]["stopped"]
            assert stopped["map"]["room_id"] == fresh["room_id"]
            final = stopped["status"]["recording"]
            assert final == deferred if pending_on_close else final["state"] == "closed"
            assert Recorder.instances[0].closed
            assert any(row[1] == "observation" for row in Recorder.instances[0].rows)
    finally:
        if not runtime.stop_event.is_set():
            runtime.close()


def test_disabled_mapping_endpoint_does_not_start_capture(monkeypatch, tmp_path):
    runtime = make_runtime(monkeypatch, tmp_path, mapping=False)
    assert runtime.background_mapping is None
    with endpoint(runtime) as request:
        assert request()[:2] == (200, {"status": {"state": "disabled"}, "map": None})
    assert not runtime.threads and not (tmp_path / "mapping").exists()
    assert runtime.sim.control_calls == [] and runtime.sim.data.time == 0.


def test_real_sensor_exposures_release_physics_locks_and_use_one_snapshot(monkeypatch):
    runtime = fixture_runtime()
    runtime.sensor_settings = {"lidar_enabled": True, "camera_enabled": True, "lidar_dropout": 0.}
    sampler = MeasuredSampler()
    entered, release = threading.Event(), threading.Event()
    observations, errors = [], []
    original_sample = sampler.lidar.sample
    before_position = runtime.sim.data.mocap_pos.copy()

    def sample(snapshot):
        entered.set()
        if not release.wait(3.):
            raise AssertionError("physics lock probe did not release raycast")
        return original_sample(snapshot)

    monkeypatch.setattr(sampler.lidar, "sample", sample)

    def capture():
        try:
            observations.append(sampler.capture(runtime))
        except Exception as exc:
            errors.append(exc)
        finally:
            sampler.close()

    thread = threading.Thread(target=capture)
    thread.start()
    try:
        assert entered.wait(3.)
        assert runtime.observation_lock.acquire(timeout=.5), "mapping held lifecycle lock during raycasting"
        try:
            assert runtime.lock.acquire(timeout=.5), "mapping held physics lock during raycasting"
            try:
                # Only advance the live fixture clock after its state was copied.
                runtime.sim.data.time = .25
            finally:
                runtime.lock.release()
        finally:
            runtime.observation_lock.release()
    finally:
        release.set()
        thread.join(10.)
    assert not thread.is_alive() and not errors
    observation = observations[0]
    assert observation["simulation_ns"] == 0 and runtime.sim.data.time == .25
    assert observation["acquisition_host"]["simulation_epoch"] == 0
    assert len(observation["points_body"]) > 40 and observation["body_height_m"] == pytest.approx(1., abs=.03)
    assert not {"labels", "geometry", "room_id", "world_from_body"}.intersection(observation)
    np.testing.assert_array_equal(runtime.sim.data.mocap_pos, before_position)
    np.testing.assert_array_equal(observation["odometry"], np.zeros(3))
    camera = observation["camera"]
    with Image.open(io.BytesIO(base64.b64decode(camera["data_base64"]))) as pixels:
        assert pixels.size == (160, 90) and np.asarray(pixels).std() > 5
