"""Coordinator and passive worker boundaries beyond standalone matcher tests."""
import json
from types import SimpleNamespace

import numpy as np
import pytest

from g1_sim import background_mapping as mapping
from g1_sim.data_capture import fixture_runtime
from g1_sim.mapping_runtime import IntegratedOdometry, MeasuredSampler


class Recorder:
    def __init__(self):
        self.rows = []
        self.closed = False
        self.fail = False

    def submit(self, kind, payload, stamp, epoch=0):
        if self.fail:
            raise RuntimeError("recording unavailable")
        identity = f"test/{len(self.rows)}"
        self.rows.append((identity, kind, payload, stamp, epoch))
        return identity

    @property
    def status(self):
        return {"committed": len(self.rows), "pending": 0}

    def close(self, timeout=5.):
        self.closed = True
        return self.status


def measured(*, epoch=0, stamp=1000000000, uncertainty=0.):
    xy = np.concatenate([np.column_stack((np.linspace(-3, 3, 80), np.full(80, 3))),
                         np.column_stack((np.full(80, -3), np.linspace(-3, 3, 80)))])
    points = np.column_stack((xy, np.full(len(xy), .7)))
    return dict(points_body=points, origin_body=np.array([.1, 0, .1]),
                odometry=np.zeros(3), body_height_m=1., epoch=epoch, simulation_ns=stamp,
                odometry_uncertainty_m=uncertainty, acquisition_host={"unix_ns": 123})


def tracker_result(pose=(0., 0., 0.), *, room=None, room_from_local=(2., -1., np.pi/2), trusted=True):
    return dict(local_pose=np.asarray(pose), room_id=room,
                room_from_local=np.asarray(room_from_local) if room else None,
                state="recognized" if room else "unknown" if trusted else "uncertain",
                trusted=trusted, local_trusted=trusted, room_trusted=bool(room) and trusted,
                residual=.02, coverage=.95, reason="scripted registration result")


def scripted_tracker(monkeypatch, results):
    """Keep localization decisions explicit while exercising the real map store."""
    results = iter(results)
    instances = []

    class Tracker:
        def __init__(self, floor_z_body):
            self.floor_z_body = floor_z_body
            instances.append(self)

        def update(self, *_):
            return next(results)

        def export_structure(self):
            return measured()["points_body"] + [0., 0., 1.]

    monkeypatch.setattr(mapping, "PoseTracker", Tracker)
    return instances


def desk_view(index, *, stamp=None, height=1., pose=(0., 0., 0.), uncertainty=0.):
    """A measured ray passing through the desk's old position to its new face."""
    c, s = np.cos(pose[2]), np.sin(pose[2])
    rotation = np.array([[c, -s], [s, c]])
    world_origin = np.array([-1.-.3*index, .05, .75])
    world_endpoint = np.array([1.35, .05, .75])

    def body(point):
        return np.r_[rotation.T @ (point[:2]-pose[:2]), point[2]-height]

    return dict(points_body=body(world_endpoint)[None], origin_body=body(world_origin),
                odometry=np.asarray(pose), body_height_m=height, epoch=0,
                simulation_ns=stamp if stamp is not None else (index+1)*1_000_000_000,
                odometry_uncertainty_m=uncertainty, acquisition_host={"unix_ns": 123+index})


def saved_desk(mapper):
    """Establish an accepted map from three measured views, in the saved frame."""
    room = mapper.store.create_room("saved-room")
    for sequence, x in enumerate([-1., -1.3, -1.6], 1):
        # A quarter turn and [2,-1] translation maps local x to saved y.
        mapper.store.ingest(room, capture_id=f"saved/{sequence}", epoch=0,
            sequence=sequence, timestamp_ns=sequence*100_000_000,
            origins=[1.95, x-1., .75], endpoints=[[1.95, .05, .75], [1.95, 2.05, 1.75]],
            hits=[True, True], localization_confidence=1.)
    mapper.store.accept_room(room, localization_structure=[[1.95, 2.05, 1.75]])
    return room


def test_unknown_observations_are_recorded_and_truth_or_stale_frames_never_mutate_map(tmp_path):
    recorder = Recorder()
    mapper = mapping.BackgroundMapper(tmp_path, recorder)
    try:
        result = mapper.process(measured(epoch=2))
        assert result["state"] == "unknown"
        assert len(mapper.store.list_rooms()) == 1
        room = mapper.store.list_rooms()[0]
        assert mapper.store.snapshot(room)["state"] == "provisional"
        before = mapper.store.history(room)
        count = len(recorder.rows)
        mapper.process(measured(epoch=2))
        mapper.process(measured(epoch=1, stamp=2000000000))
        assert len(recorder.rows) == count
        assert mapper.store.history(room) == before
        with pytest.raises(ValueError, match="no truth"):
            mapper.process({**measured(stamp=3000000000), "geometry": {"answer": True}})
        assert any(row[1] == "observation" for row in recorder.rows)
        observation = next(row[2] for row in recorder.rows if row[1] == "observation")
        assert observation["acquisition_host"]["unix_ns"] == 123
        assert "points_body" in observation and "geometry" not in observation
    finally:
        mapper.close()


def test_bad_odometry_records_evidence_without_contaminating_tracker(tmp_path):
    recorder = Recorder()
    mapper = mapping.BackgroundMapper(tmp_path, recorder)
    try:
        mapper.process(measured())
        assert mapper.status["map_pose"] is not None
        before = mapper.tracker.export_structure()
        result = mapper.process(measured(stamp=2000000000, uncertainty=1.))
        assert result["state"] == "uncertain"
        assert result["map_pose"] is None
        np.testing.assert_array_equal(before, mapper.tracker.export_structure())
        assert recorder.rows[-1][1] == "localization" and not recorder.rows[-1][2]["trusted"]
    finally:
        mapper.close()


def test_close_releases_recorder_and_map_lock_even_when_revision_delivery_fails(tmp_path):
    recorder = Recorder()
    mapper = mapping.BackgroundMapper(tmp_path, recorder)
    mapper.store.create_room()
    recorder.fail = True
    with pytest.raises(RuntimeError, match="recording unavailable"):
        mapper.close()
    assert recorder.closed
    restarted = mapping.BackgroundMapper(tmp_path, Recorder())
    restarted._record_revisions()
    assert restarted.recorder.rows[0][1] == "map_revision"
    restarted.close()


def test_recognition_replays_original_views_atomically_in_the_saved_frame(tmp_path, monkeypatch):
    poses = [(0., 0., 0.), (.4, -.2, .3), (.2, .3, -.4), (.5, .2, .1)]
    scripted_tracker(monkeypatch, [tracker_result(pose) for pose in poses[:3]] +
                     [tracker_result(poses[3], room="saved-room")])
    recorder = Recorder()
    mapper = mapping.BackgroundMapper(tmp_path, recorder)
    try:
        room = saved_desk(mapper)
        anchors = mapper.store.snapshot(room)["localization_structure"]
        for i, pose in enumerate(poses[:3]):
            mapper.process(desk_view(i, pose=pose, height=[1., 1.1, .9][i]))
        source = mapper.local_room
        buffered = list(mapper.pending_observations)
        assert len(buffered) == 3
        assert len(mapper.store.snapshot(source)["furniture"]) == 1
        before = mapper.store.snapshot(room)
        np.testing.assert_allclose(before["furniture"], [[1.95, .05, .75]])
        replay_calls = []
        actual_merge = mapper.store.merge_rooms

        def capture_merge(*args, **kwargs):
            replay_calls.append(kwargs["replay_observations"])
            return actual_merge(*args, **kwargs)

        monkeypatch.setattr(mapper.store, "merge_rooms", capture_merge)

        result = mapper.process(desk_view(3, pose=poses[3]))
        assert result["room_id"] == room and result["state"] == "recognized"
        map_pose = result["map_pose"]
        assert map_pose["room_id"] == room
        np.testing.assert_allclose([map_pose["x_m"], map_pose["y_m"], map_pose["yaw_rad"]],
                                   [1.8, -.5, np.pi/2+.1])
        assert map_pose["body_height_m"] == 1.
        current_observation = [row for row in recorder.rows if row[1] == "observation"][-1]
        assert map_pose["capture_id"] == current_observation[0]
        assert map_pose["clock_scope"] == current_observation[2]["capture_clock_scope"]
        assert map_pose["simulation_ns"] == current_observation[3] == 4_000_000_000
        assert not mapper.pending_observations
        assert source not in mapper.store.list_rooms()
        after = mapper.store.snapshot(room)
        np.testing.assert_allclose(after["furniture"], [[1.95, .35, .75]])
        assert after["localization_structure"] == anchors

        events = mapper.store.history(room, after_revision=before["revision"])
        merge = next(e for e in events if e["kind"] == "trusted_merge")
        assert merge["provenance"]["replay_capture_ids"] == [b["capture_id"] for b in buffered]
        assert merge["provenance"]["furniture_transfer"] == "measured_ray_replay"
        operations = [op for event in events for op in event["operations"]]
        removed = next(op for op in operations if op["action"] == "free")
        evidence = removed["evidence"]
        assert [e["capture_id"] for e in evidence] == [b["capture_id"] for b in buffered]
        assert [e["timestamp_ns"] for e in evidence] == [b["timestamp_ns"] for b in buffered]
        assert len(replay_calls) == 1
        for i, (actual, original) in enumerate(zip(replay_calls[0], buffered)):
            provenance = actual["provenance"]
            assert provenance["original_capture_clock_scope"] == original["clock_scope"]
            assert provenance["original_local_tracking_quality"]["local_trusted"]
            assert provenance["registration"] == merge["provenance"]["provenance"]["registration"]
            np.testing.assert_allclose(actual["origins"], [1.95, -2.-.3*i, .75])
            np.testing.assert_allclose(actual["endpoints"], [[1.95, .35, .75]])
        update = next(e for e in events if any(op["action"] == "free" for op in e["operations"]))
        assert update["provenance"] == replay_calls[0][-1]["provenance"]
        # Replay observations precede the current capture in the same generation.
        cursor = mapper.store.db.execute("SELECT epoch,sequence,timestamp_ns FROM rooms WHERE id=?", (room,)).fetchone()
        assert tuple(cursor) == (mapper.storage_epoch, 4, 4_000_000_000)
    finally:
        mapper.close()


@pytest.mark.parametrize("failure_stage", ["during_merge", "after_merge"])
def test_replay_failure_resets_the_frame_without_reusing_a_registration(tmp_path, monkeypatch, failure_stage):
    instances = scripted_tracker(monkeypatch,
        [tracker_result() for _ in range(3)] + [tracker_result(room="saved-room"), tracker_result()])
    recorder = Recorder()
    mapper = mapping.BackgroundMapper(tmp_path, recorder)
    try:
        room = saved_desk(mapper)
        for i in range(3):
            mapper.process(desk_view(i))
        source, generation = mapper.local_room, mapper.storage_epoch
        before = mapper.store.snapshot(room)
        history_before = mapper.store.history(room)
        source_before = mapper.store.snapshot(source)
        captures_before = [tuple(row) for row in mapper.store.db.execute("SELECT * FROM captures ORDER BY room,id")]
        actual_events, actual_ingest = mapper.store._events, mapper.store.ingest

        def fail_merge(*args, **kwargs):
            result = actual_events(*args, **kwargs)
            if args[1] == "trusted_merge":
                raise RuntimeError("interrupted merge after replay writes")
            return result

        def fail_current(room_id, **kwargs):
            if room_id == room and "capture_source" in kwargs.get("provenance", {}):
                raise RuntimeError("current capture write unavailable")
            return actual_ingest(room_id, **kwargs)

        with monkeypatch.context() as fault:
            if failure_stage == "during_merge":
                fault.setattr(mapper.store, "_events", fail_merge)
            else:
                fault.setattr(mapper.store, "ingest", fail_current)
            with pytest.raises(RuntimeError, match="interrupted merge|current capture"):
                mapper.process(desk_view(3))

        assert mapper.tracker is None and mapper.local_room is None
        assert not mapper.pending_observations and not mapper.local_views and not mapper.local_capture_ids
        assert mapper.status["state"] == "uncertain"
        assert mapper.status["map_pose"] is None
        if failure_stage == "during_merge":
            assert mapper.store.snapshot(room) == before
            assert mapper.store.history(room) == history_before
            assert mapper.store.snapshot(source) == source_before
            assert [tuple(row) for row in mapper.store.db.execute("SELECT * FROM captures ORDER BY room,id")] == captures_before
        else:
            # The completed replay transaction remains valid even when the next
            # observation fails; it must not be replayed under a different fit.
            np.testing.assert_allclose(mapper.store.snapshot(room)["furniture"], [[1.95, .35, .75]])
            assert source not in mapper.store.list_rooms()
        evidence = [row for row in recorder.rows if row[1] == "observation"]
        assert len(evidence) == 4  # Original capture persists even when map work fails.
        mapper.process(desk_view(4))
        assert mapper.storage_epoch == generation+1 and len(instances) == 2
        assert mapper.local_room not in (room, source)
        assert len(mapper.pending_observations) == 1
        assert mapper.pending_observations[0]["epoch"] == generation+1
    finally:
        mapper.close()


@pytest.mark.parametrize("excluded", ["too_old", "wrong_frame", "untrusted", "odometry_uncertain"])
def test_replay_excludes_old_or_untrusted_views_without_copying_their_furniture(tmp_path, monkeypatch, excluded):
    scripted_tracker(monkeypatch, [tracker_result() for _ in range(3)] +
                     [tracker_result(room="saved-room")])
    mapper = mapping.BackgroundMapper(tmp_path, Recorder())
    try:
        room = saved_desk(mapper)
        old = mapper.store.snapshot(room)["furniture"]
        for i in range(3):
            stamp = [1_000_000_000, 32_000_000_000, 33_000_000_000][i] if excluded == "too_old" else None
            mapper.process(desk_view(i, stamp=stamp))
        earlier = mapper.pending_observations[0]
        if excluded == "wrong_frame":
            earlier["epoch"] -= 1
        elif excluded == "untrusted":
            earlier["local_quality"]["local_trusted"] = False
        elif excluded == "odometry_uncertain":
            earlier["local_quality"]["odometry_uncertainty_m"] = .2
        excluded_id = earlier["capture_id"]
        # Repeat the newest origin: this current capture is not a third
        # independent view, so two eligible replays cannot erase the old desk.
        mapper.process(desk_view(2, stamp=34_000_000_000 if excluded == "too_old" else 4_000_000_000))
        assert mapper.store.snapshot(room)["furniture"] == old
        merge = next(e for e in mapper.store.history(room) if e["kind"] == "trusted_merge")
        assert len(merge["provenance"]["replay_capture_ids"]) == 2
        assert excluded_id not in merge["provenance"]["replay_capture_ids"]
        assert mapper.store.db.execute("SELECT 1 FROM captures WHERE room=? AND id=?", (room, excluded_id)).fetchone() is None
    finally:
        mapper.close()


def test_capture_clock_generation_survives_restart_and_differs_from_map_frame(tmp_path, monkeypatch):
    scripted_tracker(monkeypatch, [tracker_result() for _ in range(4)])
    first = Recorder()
    mapper = mapping.BackgroundMapper(tmp_path, first)
    mapper.process(desk_view(0))
    original_clock, original_frame = mapper.clock_generation, mapper.storage_epoch
    mapper.tracker = None  # Starting another local map does not reset acquisition time.
    mapper.process(desk_view(1))
    assert mapper.storage_epoch == original_frame+1
    assert mapper.clock_generation == original_clock
    observations = [row for row in first.rows if row[1] == "observation"]
    first_scope = observations[0][2]["capture_clock_scope"]
    assert observations[1][2]["capture_clock_scope"] == first_scope
    mapper.close()

    second = Recorder()
    restarted = mapping.BackgroundMapper(tmp_path, second)
    try:
        # Simulator epoch/time may repeat after a process restart, but the
        # durable capture clock scope must not collide with the earlier run.
        restarted.process(desk_view(0))
        assert restarted.clock_generation == original_clock+1
        restarted.process(desk_view(1))
        observations = [row for row in second.rows if row[1] == "observation"]
        assert observations[0][2]["capture_clock_scope"] != first_scope
        assert observations[0][2]["capture_clock_scope"] == observations[1][2]["capture_clock_scope"]
        assert observations[0][3] == 1_000_000_000
        assert observations[0][4] == original_clock+1
        assert json.loads((tmp_path/"capture-generation.json").read_text()) == original_clock+1
    finally:
        restarted.close()


def test_odometry_gap_recovers_in_a_new_frame_without_integrating_missing_time():
    odometry = IntegratedOdometry()
    np.testing.assert_array_equal(odometry.update(0, 0, [1, 0, 0], 0)[0], [0, 0, 0])
    first = odometry.generation
    assert odometry.update(0, 1000000000, [1, 0, 0], 0)[0][0] > .9
    np.testing.assert_array_equal(odometry.update(0, 9000000000, [1, 0, 0], 0)[0], [0, 0, 0])
    assert odometry.generation == first+1
    assert odometry.update(0, 10000000000, [1, 0, 0], 0)[0][0] > .9


def test_measured_sampler_is_passive_and_has_no_absolute_position_labels():
    runtime = fixture_runtime()
    runtime.sensor_settings = {"lidar_enabled": True, "camera_enabled": False, "lidar_dropout": 0.}
    sampler = MeasuredSampler()
    try:
        before = runtime.sim.data.mocap_pos.copy()
        data = sampler.capture(runtime)
        np.testing.assert_array_equal(before, runtime.sim.data.mocap_pos)
        np.testing.assert_array_equal(data["odometry"], [0, 0, 0])
        assert .98 < data["body_height_m"] < 1.02
        assert "labels" not in data and "geometry" not in data and "room_id" not in data
        assert sampler.capture(runtime) is None
        runtime.sim.mode = "paused"
        assert sampler.capture(runtime) is None
    finally:
        sampler.close()
