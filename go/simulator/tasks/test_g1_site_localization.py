import time
import os
import json
from pathlib import Path
from threading import Lock
from collections import deque
from types import SimpleNamespace

import numpy as np
import pytest

from g1_route import LiveGrid, floor_plan_path
from g1_site_localization import (ANCHORED_LIMITS, CAMERA_TIEBREAK_MIN_FIT, MAX_AGE, MAX_GRID_AGE, G1Refusal,
                                  G1SiteLocalization, structural_cells)
from go2_localization import Go2Localization
from site_route import N, ORIGIN, SiteRouter, cell_of


def test_structural_cells_need_vertical_span():
    tall, low = structural_cells([np.array([[1.01, 0, .2], [1.02, 0, .95], [.64, 0, .2]])])
    assert len(tall) == len(low) == 1
    assert tall[0, 0] > low[0, 0]


def test_anchored_room_fit_accepts_a_weaker_but_distinct_match_and_explains_the_limit():
    engine = Go2Localization.__new__(Go2Localization)
    engine.lock = Lock()
    engine.anchored_limits = ANCHORED_LIMITS
    engine.transform, engine.stuck = None, None
    engine.source = {"tall": np.zeros((220, 2)), "site_anchor": {"odom_epoch": "epoch"}}
    engine.settled = lambda: True
    engine.save = lambda: None
    fit = {"yaw_rad": 0., "translation_xy_m": [0., 0.]}
    engine.field = SimpleNamespace(locate=lambda source: (fit, .14, .07))
    engine.align()
    assert engine.state == "unsure"

    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.engine = engine
    reader.state_at = reader.frames_at = time.monotonic()
    reader.scan_at = reader.state_at - 2.
    reader.packet_age = None
    reader.anchor = None
    checks = {item["label"]: item for item in reader.alignment_checks()}
    assert checks["Wall fit"]["value"] == .14
    assert checks["Wall fit"]["limit"] == .15
    assert checks["BI wall scan age"]["value"] >= 2.
    assert checks["BI wall scan age"]["limit"] == MAX_AGE

    engine.field.locate = lambda source: (fit, .16, .08)
    engine.align()
    assert engine.state == "placed"
    engine.transform = None
    del engine.source["site_anchor"]
    engine.align()
    assert engine.state == "starting"


def test_adapter_ignores_g1_saved_map_and_refuses_frozen_frames():
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.lock = Lock()
    reader.epoch = 0
    reader.anchor = None
    reader.still_pose = None
    reader.samples = deque([np.array([[1.01, 0, .15], [1.02, 0, .95]])])
    reader.trajectory = deque()
    reader.state = None
    reader.scan_at = time.monotonic()
    state = {"x": 1, "y": 2, "yaw": .2, "map_x": 900, "map_y": -900,
             "map_yaw": 99, "located": False, "map": None,
             "lidar_age_s": .02, "frames": 50, "calibrated": True}
    reader.add_state(state)
    assert reader.source()["pose"] == [1, 2, 0., .2]
    reader.frames_at -= 3
    reader.add_state(state)
    assert not reader.is_fresh()
    reader.add_state({**state, "frames": 20})
    assert not reader.samples and reader.epoch == 1


def test_reverify_uses_independent_live_wall_view_after_a_stationary_restart():
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.verified_view = None
    reader.odom_epoch = "before"
    reader.anchor = {"odom_epoch": "before", "odom_xy": [0., 0.], "odom_yaw": 0.,
                     "site_xy": [0., 0.], "site_yaw": 0., "margin_m": .5, "yaw_margin": .5}
    now = time.monotonic()
    reader.floor_at, reader.still_at = now, now - 3.
    reader.state = ((0., 0., 0.), 100, "idle")
    axis = np.arange(-2.05, 2.05, .08)
    wall = np.repeat(2.05, len(axis))
    tall = np.concatenate([np.c_[axis, wall], np.c_[axis, -wall], np.c_[wall, axis], np.c_[-wall, axis]])
    reader.engine = SimpleNamespace(state="placed", transform={"yaw_rad": 0., "translation_xy_m": [0., 0.]},
        source={"pose": [0., 0., 0., 0.], "tall": tall}, confidence={"best": .4, "runner_up": .2},
        field=SimpleNamespace(quality=lambda source, fit: .4, distances=lambda points: np.zeros(len(points))))
    reader.reverify()
    assert reader.verified_view.epoch == "before"

    reader.odom_epoch = "after"
    reader.state = ((.4, -.25, 0.), 100, "idle")
    reader.engine.source = {"pose": [.4, -.25, 0., 0.], "tall": tall + [.4, -.25]}
    reader.engine.transform["translation_xy_m"] = [-.4, .25]
    reader.engine.confidence["runner_up"] = .35
    reader.reverify()
    assert reader.anchor["odom_epoch"] == "before"

    reader.engine.confidence["runner_up"] = .2
    reader.engine.transform["translation_xy_m"] = [-.4, .5]
    reader.reverify()
    assert reader.anchor["odom_epoch"] == "before"

    reader.engine.transform["translation_xy_m"] = [-.4, .25]
    reader.reverify()
    assert reader.anchor["odom_epoch"] == "after"
    assert reader.can_walk(reader.engine.transform)


def test_studio_passage_preference_keeps_the_preview_on_the_far_side_of_the_column():
    fixture = os.environ.get("WENDY_TASK_ROOM_FIXTURES")
    if not fixture:
        pytest.skip("Office survey regression requires WENDY_TASK_ROOM_FIXTURES")
    demo = Path(fixture)
    preview = json.loads((demo / "scripts/go2-live-map/room3-preview.json").read_text())
    preferences = json.loads((demo / "ey-go2-bi/config/g1-route-preferences.json").read_text())
    start, goal = np.array([6.92, -3.49]), np.array([4.292, -1.802])
    without_preference = G1SiteLocalization(preview, "")
    with_preference = G1SiteLocalization(preview, "", route_preferences=preferences)

    shortcut = floor_plan_path(without_preference.fixed_floor, without_preference.floor_plan_preview, start, goal)
    detour = floor_plan_path(with_preference.fixed_floor, with_preference.floor_plan_preview, start, goal)
    assert shortcut and detour
    assert min(y for _, y in shortcut) < -4.
    assert min(y for _, y in detour) < -4.
    assert not with_preference.room_floor[cell_of((6.285, -1.475))]
    with pytest.raises(ValueError, match="wrong_site"):
        G1SiteLocalization(preview, "", route_preferences={**preferences, "model_revision": "different"})


def test_floor_colors_cover_the_whole_survey_without_live_pose_or_clearance():
    fixture = os.environ.get("WENDY_TASK_ROOM_FIXTURES")
    if not fixture:
        pytest.skip("Office survey regression requires WENDY_TASK_ROOM_FIXTURES")
    demo = Path(fixture)
    preview = json.loads((demo / "scripts/go2-live-map/room3-preview.json").read_text())
    preferences = json.loads((demo / "ey-go2-bi/config/g1-route-preferences.json").read_text())
    reader = G1SiteLocalization(preview, "", route_preferences=preferences)
    result = reader.preview({**reader.engine.identity, "floor_colors": True})
    size = result["cell_m"]

    def cells(rows):
        return sum(round((x1 - x0) / size) for x0, _, x1 in rows)

    green, red = cells(result["green_rows"]), cells(result["red_rows"])
    assert result["read_only"]
    assert green == np.count_nonzero(reader.fixed_floor)
    assert red > 0 and green + red == np.count_nonzero(SiteRouter(preview).floor)
    assert "next_xy_m" not in result


def test_column_route_can_offer_onboard_check_without_the_extra_floor_plan_buffer():
    fixture = os.environ.get("WENDY_TASK_ROOM_FIXTURES")
    if not fixture:
        pytest.skip("Office survey regression requires WENDY_TASK_ROOM_FIXTURES")
    demo = Path(fixture)
    preview = json.loads((demo / "scripts/go2-live-map/room3-preview.json").read_text())
    preferences = json.loads((demo / "ey-go2-bi/config/g1-route-preferences.json").read_text())
    reader = G1SiteLocalization(preview, "", route_preferences=preferences)
    start = np.array([6.5283, -4.2693])
    reader.motion_pose = lambda: ({}, start, np.eye(2), np.zeros(2))
    identity = reader.engine.identity
    result = reader.preview({**identity, "goal_xy_m": [3.8826, -1.4831]})
    assert result["preview_only"] and result["next_xy_m"] is None
    assert result["robot_check_xy_m"] is not None
    step = {**identity, "goal_xy_m": result["robot_check_xy_m"], "placement_id": result["placement_id"]}
    with pytest.raises(ValueError, match="route_not_clear_on_site"):
        reader.plan(step)
    assert reader.plan({**step, "robot_check": True})["goal"] == step["goal_xy_m"]

    odds = np.full((N, N), -1.)
    odds[cell_of(tuple(result["robot_check_xy_m"]))] = 3.
    reader.live_grid = (time.monotonic(), LiveGrid(np.full(2, ORIGIN), odds))
    with pytest.raises(ValueError, match="g1_confirmed_obstacle"):
        reader.plan({**step, "robot_check": True})


def test_aligned_map_points_and_route_preview_do_not_require_live_occupancy():
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.lock = Lock()
    reader.engine = SimpleNamespace(lock=Lock(), identity={})
    reader.motion_pose = lambda: ({}, np.zeros(2), np.eye(2), np.zeros(2))
    reader.placement_id = lambda fit: "current-placement"
    reader.room_floor = reader.fixed_floor = reader.floor_plan_preview = np.ones((N, N), dtype=bool)
    reader.mapped_obstacles = np.empty((0, 2))
    reader.live_grid = None

    coverage = reader.preview({"coverage": True})
    assert coverage["map_xy_m"] and coverage["floor_plan_rows"]
    assert coverage["available_xy_m"] == coverage["destination_rows"] == []
    result = reader.preview({"goal_xy_m": [2., 0.]})
    assert result["path_xy_m"][-1] == [2., 0.]
    assert result["read_only"] and result["preview_only"] and result["next_xy_m"] is None
    assert result["reason"] == "live_lidar_grid_unavailable"
    assert .45 <= result["robot_check_xy_m"][0] <= 1.
    with pytest.raises(ValueError, match="live_lidar_grid_unavailable"):
        reader.fresh_grid()

    odds = np.zeros((N, N))
    odds[cell_of((2., 0.))] = 3.
    reader.live_grid = (time.monotonic(), LiveGrid(np.full(2, ORIGIN), odds))
    blocked = reader.preview({"goal_xy_m": [2., 0.]})
    assert blocked["reason"] == "g1_goal_lidar_obstacle"
    assert blocked["robot_check_xy_m"] is None


def test_exit_start_rechecks_placement_and_live_grid():
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    now = time.monotonic()
    reader.lock = Lock()
    reader.state = ((0., 0., 0.), 20, "idle")
    reader.samples = [np.zeros((1, 3))]
    reader.state_at = reader.scan_at = reader.frames_at = now
    reader.epoch = reader.aligned_epoch = 1
    reader.odom_epoch = "epoch"
    reader.engine = SimpleNamespace(lock=Lock(), identity={}, state="placed",
                                    transform={"yaw_rad": 0., "translation_xy_m": [0., 0.]},
                                    hold_until=0., clock=time.monotonic)
    reader.anchor = {"odom_epoch": "epoch", "odom_xy": [0., 0.], "odom_yaw": 0.,
                     "site_xy": [0., 0.], "site_yaw": 0., "margin_m": .5, "yaw_margin": .5}
    reader.room_floor = np.ones((N, N), dtype=bool)
    reader.room_floor[cell_of((.6, 0.))] = False
    reader.fixed_floor = reader.room_floor.copy()
    reader.live_grid = (now, LiveGrid(np.full(2, ORIGIN), np.full((N, N), -1.)))
    request = {"goal_xy_m": [-.7, 0.]}
    with pytest.raises(ValueError, match="route_not_clear_on_site"):
        reader.plan(request)
    request["placement_id"] = reader.placement_id(reader.engine.transform)
    assert reader.plan(request)["goal"] == [-.7, 0.]
    with pytest.raises(ValueError, match="route_not_clear_on_site"):
        reader.plan({**request, "goal_xy_m": [.9, 0.]})
    reader.live_grid = (now, LiveGrid(np.full(2, ORIGIN), np.zeros((N, N))))
    with pytest.raises(ValueError, match="g1_next_leg_unverified"):
        reader.plan(request)
    reader.live_grid = (now - (MAX_GRID_AGE + 1), reader.live_grid[1])
    with pytest.raises(ValueError, match="live_lidar_grid_unavailable"):
        reader.plan(request)
    assert reader.plan({**request, "robot_check": True})["goal"] == [-.7, 0.]
    reader.fixed_floor[:] = True
    reader.live_grid = (now, LiveGrid(np.full(2, ORIGIN), np.full((N, N), -1.)))
    furniture_goal = {**request, "goal_xy_m": [.9, 0.]}
    assert reader.plan(furniture_goal)["goal"] == [.9, 0.]
    reader.live_grid[1].log_odds[cell_of((.6, 0.))] = 2.
    with pytest.raises(ValueError, match="g1_next_leg_unverified"):
        reader.plan(furniture_goal)
    with pytest.raises(ValueError, match="g1_confirmed_obstacle"):
        reader.plan({**furniture_goal, "robot_check": True})


def test_marked_pose_replaces_anchor_only_for_current_idle_odometry():
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.anchor = None
    reader.verified_view = object()
    reader.engine = SimpleNamespace(identity={"site_id": "test"})
    reader.fixed_floor = np.ones((N, N), dtype=bool)
    reader.lock = Lock()
    reader.is_fresh = lambda: True
    reader.still_at = time.monotonic() - 3
    reader.state = ((.2, -.1, .3), 50, "idle")
    reader.odom_epoch = "new"
    reader.epoch = 7
    request = {"site_id": "test", "goal_xy_m": [1., 0.], "heading_rad": .4, "odom_epoch": "old"}
    with pytest.raises(ValueError, match="alignment_changed"):
        reader.recalibrate(request)
    assert reader.anchor is None and reader.epoch == 7
    assert reader.recalibrate({**request, "odom_epoch": "new"}) == {"accepted": True}
    assert reader.anchor["odom_xy"] == [.2, -.1]
    assert reader.anchor["site_xy"] == [1., 0.]
    assert reader.anchor["site_yaw"] == .4
    assert reader.verified_view is None and reader.epoch == 8


def test_state_dir_works_outside_a_checkout_and_honours_the_setting():
    from g1_site_localization import state_dir
    assert state_dir("/app/g1_site_localization.py", {}) == Path("/config")
    assert state_dir("/repo/demo/ey-room-perception/g1_site_localization.py", {}) == Path("/repo/.runtime")
    assert state_dir("/app/g1_site_localization.py", {"G1_SITE_STATE_DIR": "/somewhere"}) == Path("/somewhere")


def _sample_camera_pose(walls=()):
    from site_camera import SiteCameraPose
    pose = SiteCameraPose({
        "schema": "wendy.site-camera-pose.v1",
        "camera_id": "11111111-1111-1111-1111-111111111111",
        "site_id": "22222222-2222-2222-2222-222222222222",
        "model_revision": "33333333-3333-3333-3333-333333333333",
        "model_sha256": "a" * 64,
        "image_size": [640, 480],
        "position_usd_m": [0.0, 2.2, 0.0],
        "floor_y_m": 0.0,
        "yaw_deg": 0.0,       # looks along +X (site +X, y=0)
        "pitch_deg": -20.0,
        "roll_deg": 0.0,
        "focal_px": 500.0,
        "reprojection_rms_px": 2.0,
    })
    pose.walls = walls
    return pose


def _dummy_jpeg_data_url():
    import base64
    import io
    from PIL import Image
    buf = io.BytesIO()
    Image.new("RGB", (640, 480), (120, 120, 120)).save(buf, format="JPEG")
    return "data:image/jpeg;base64," + base64.b64encode(buf.getvalue()).decode()


def test_camera_observation_file_requires_fresh_matching_room_frames(tmp_path):
    from g1_site_localization import camera_observations, CAMERA_TIEBREAK_FRAME_MAX_AGE_S
    pose = _sample_camera_pose()
    identity = {key: getattr(pose, key) for key in ("site_id", "model_revision", "model_sha256")}
    calibration = {"schema": "wendy.site-camera-pose.v1", **identity,
                   "camera_id": pose.camera_id, "image_size": [640, 480],
                   "position_usd_m": [0., 2.2, 0.], "floor_y_m": 0.,
                   "yaw_deg": 0., "pitch_deg": -20., "roll_deg": 0.,
                   "focal_px": 500., "reprojection_rms_px": 2.}
    fresh = {"calibration": calibration, "frame_id": "frame-1", "source_received_at": 100.,
             "raw_data_url": _dummy_jpeg_data_url()}
    rows = [fresh,
            {**fresh, "source_received_at": 100. - CAMERA_TIEBREAK_FRAME_MAX_AGE_S - 1},
            {**fresh, "source_received_at": 101.},
            {**fresh, "source_received_at": float("nan")},
            {**fresh, "frame_id": ""},
            {**fresh, "raw_data_url": "https://example.test/untrusted.jpg"},
            {**fresh, "calibration": {**calibration, "model_sha256": "b" * 64}}]
    path = tmp_path / "cameras.json"
    path.write_text(json.dumps(rows))
    accepted = camera_observations(path, identity, now=100.)
    assert len(accepted) == 1 and accepted[0]["frame_id"] == "frame-1"
    assert accepted[0]["pose"].model_sha256 == identity["model_sha256"]
    path.write_text(json.dumps([fresh] * 17))
    with pytest.raises(ValueError, match="at most 16"):
        camera_observations(path, identity, now=100.)


def test_project_g1_box_handles_visible_behind_camera_and_behind_wall():
    from g1_site_localization import project_g1_box
    pose = _sample_camera_pose()
    visible = project_g1_box(pose, [3.0, 0.0])
    assert visible is not None
    x0, y0, x1, y1 = visible["bbox_1000"]
    assert 0 <= x0 < x1 <= 1000 and 0 <= y0 < y1 <= 1000
    assert visible["distance_m"] == 3.0
    # Behind the camera
    assert project_g1_box(pose, [-2.0, 0.0]) is None
    # Beyond max_range (9 m default)
    assert project_g1_box(pose, [12.0, 0.0]) is None
    # Occluded by a scan wall at x=1.5
    walled = _sample_camera_pose(walls=[((1.5, -2.0), (1.5, 2.0))])
    assert project_g1_box(walled, [3.0, 0.0]) is None


def test_inspect_g1_candidate_renders_images_and_parses_vlm_reply():
    import io
    from g1_site_localization import inspect_g1_candidate
    captured = {}

    class FakeResp(io.BytesIO):
        def __enter__(self): return self
        def __exit__(self, *args): pass

    class FakeOpener:
        def open(self, req, timeout=10):
            body = json.loads(req.data.decode())
            captured["images"] = [p for p in body["messages"][0]["content"] if p["type"] == "image_url"]
            captured["schema"] = body["response_format"]["json_schema"]["schema"]
            reply = {"choices": [{"message": {"content": json.dumps(captured.get("answer") or {
                "what_is_inside_box": "grey bipedal humanoid robot",
                "humanoid_robot_inside_box": True,
                "robot_posture": "standing",
                "confidence": "high",
            })}}]}
            return FakeResp(json.dumps(reply).encode())

    ask = lambda: inspect_g1_candidate(
        {"camera_id": "cam1", "raw_data_url": _dummy_jpeg_data_url()},
        [350, 250, 550, 750],
        vlm_url="http://127.0.0.1:18091",
        model="test-vlm",
        opener=FakeOpener(),
    )
    result = ask()
    assert len(captured["images"]) == 2
    assert result["present"] is True and result["confidence"] == "high" and result["posture"] == "standing"
    assert "humanoid" in result["what_is_there"]
    assert "robot_posture" in captured["schema"]["required"]

    # 4 Dec: a second G1 lying on its back in Room 1 is not the live one.
    captured["answer"] = {"what_is_inside_box": "a grey and black bipedal humanoid robot lying on its back on the floor",
                          "humanoid_robot_inside_box": True, "robot_posture": "lying_or_sitting", "confidence": "high"}
    result = ask()
    assert result["present"] is False and result["posture"] == "lying_or_sitting" and "lying" in result["what_is_there"]

    captured["answer"] = {"what_is_inside_box": "robot", "humanoid_robot_inside_box": True, "confidence": "high"}
    with pytest.raises(ValueError):
        ask()


def test_select_camera_tiebreak_picks_confirmed_runner_up_and_refuses_unsafe_cases():
    from g1_site_localization import select_camera_tiebreak
    pose = _sample_camera_pose()
    cam = {"camera_id": pose.camera_id, "camera_name": "wendy-fb44", "pose": pose, "raw_data_url": ""}
    # Candidate 0 (wrong spot, higher lidar score 0.561) at (2.5, -0.7); Candidate 1 (real spot, 0.518) at (4.5, 0.5)
    tf_wrong = {"yaw_rad": 0.0, "translation_xy_m": [2.5, -0.7]}
    tf_right = {"yaw_rad": 1.2, "translation_xy_m": [4.5, 0.5]}
    box_wrong = None
    box_right = None
    from g1_site_localization import project_g1_box
    box_wrong = project_g1_box(pose, [2.5, -0.7])["bbox_1000"]
    box_right = project_g1_box(pose, [4.5, 0.5])["bbox_1000"]

    def inspector_picks_right(camera, bbox):
        if bbox == box_right:
            return {"present": True, "confidence": "high", "what_is_there": "Unitree G1 humanoid robot"}
        return {"present": False, "confidence": "high", "what_is_there": "empty floor"}

    # 3 Dec scenario: wrong spot ruled out, real spot confirmed
    res = select_camera_tiebreak([(0.561, tf_wrong), (0.518, tf_right)], [0., 0.], 0., [cam], inspector=inspector_picks_right)
    assert res["status"] == "confirmed"
    assert res["winner"]["transform"] == tf_right
    assert res["winner"]["camera_name"] == "wendy-fb44"

    # Two robots / both boxes look positive (even if second is medium confidence) -> refuse
    def inspector_both(camera, bbox):
        conf = "high" if bbox == box_right else "medium"
        return {"present": True, "confidence": conf, "what_is_there": "humanoid robot"}
    assert select_camera_tiebreak([(0.561, tf_wrong), (0.518, tf_right)], [0., 0.], 0., [cam],
                                  inspector=inspector_both)["status"] == "ambiguous_camera"

    # Low/medium confidence on sole positive -> refuse
    def inspector_medium(camera, bbox):
        if bbox == box_right:
            return {"present": True, "confidence": "medium", "what_is_there": "blurry figure"}
        return {"present": False, "confidence": "high", "what_is_there": "empty floor"}
    assert select_camera_tiebreak([(0.561, tf_wrong), (0.518, tf_right)], [0., 0.], 0., [cam],
                                  inspector=inspector_medium)["status"] == "low_confidence"

    # Higher-scoring candidate is in a camera blind spot -> refuse to overrule blindly
    tf_blind = {"yaw_rad": 0.0, "translation_xy_m": [-3.0, 0.0]}
    assert select_camera_tiebreak([(0.561, tf_blind), (0.518, tf_right)], [0., 0.], 0., [cam],
                                  inspector=inspector_picks_right)["status"] == "higher_candidate_unverified"

    # Higher-scoring candidate had VLM uncertainty (confidence=low) -> not ruled out -> refuse
    def inspector_uncertain_top(camera, bbox):
        if bbox == box_right:
            return {"present": True, "confidence": "high", "what_is_there": "Unitree G1"}
        return {"present": False, "confidence": "low", "what_is_there": "occluded"}
    assert select_camera_tiebreak([(0.561, tf_wrong), (0.518, tf_right)], [0., 0.], 0., [cam],
                                  inspector=inspector_uncertain_top)["status"] == "higher_candidate_unverified"

    # Same-spot 180-deg flipped yaw rival within 0.85 m -> refuse
    tf_flipped = {"yaw_rad": 1.2 + np.pi, "translation_xy_m": [4.5, 0.5]}
    assert select_camera_tiebreak([(0.561, tf_right), (0.500, tf_flipped)], [0., 0.], 0., [cam],
                                  inspector=lambda c, b: {"present": True, "confidence": "high", "what_is_there": "G1"}
                                  )["status"] == "ambiguous_camera"
    # Even if the flipped rival was slightly below the camera pool band, rival_band catches same-spot heading tie
    assert select_camera_tiebreak([(0.561, tf_right), (0.460, tf_flipped)], [0., 0.], 0., [cam],
                                  inspector=inspector_picks_right, band=0.05, rival_band=0.12)["status"] == "heading_ambiguous"

    # Cluttered near-table wall fit (0.31 >= 0.28) is allowed when visually confirmed
    assert select_camera_tiebreak([(0.31, tf_right)], [0., 0.], 0., [cam],
                                  inspector=inspector_picks_right)["status"] == "confirmed"

    # Weak wall fit (< 0.28) -> refuse before calling VLM
    called = []
    assert select_camera_tiebreak([(0.27, tf_right)], [0., 0.], 0., [cam],
                                  inspector=lambda c, b: called.append(b))["status"] == "wall_fit_weak"
    assert called == []


def test_try_camera_tiebreak_anchors_when_idle_and_respects_motion_and_operator_anchor():
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.lock = Lock()
    reader.epoch = 3
    reader.odom_epoch = "ep-1"
    reader.anchor = None
    reader.verified_view = object()
    reader.still_at = time.monotonic() - 5.
    reader.camera_tiebreak_at = 0.
    reader.last_camera_tiebreak = None
    reader.state = ((0.1, -0.2, 0.3), 80, "idle")
    reader.is_fresh = lambda: True
    reader.engine = SimpleNamespace(lock=Lock(), last_candidates=[
        (0.54, {"yaw_rad": 0.0, "translation_xy_m": [0.45, -2.9]}),
        (0.52, {"yaw_rad": 1.0, "translation_xy_m": [3.5, -0.3]}),
    ])

    # Movement during the VLM call prevents applying the anchor
    def move_mid_call(candidates, odom_xy, odom_yaw):
        reader.state = ((0.3, -0.2, 0.3), 85, "going")
        return {"status": "confirmed", "checked": [], "winner": {
            "site_xy": [3.5, -0.3], "site_yaw": 1.3, "camera_id": "c1", "camera_name": "wendy-fb44",
        }}
    reader.camera_tiebreak_fn = move_mid_call
    assert reader.try_camera_tiebreak(3) is False
    assert reader.anchor is None and reader.epoch == 3

    # Operator recalibration during the VLM call is never overwritten
    reader.state = ((0.1, -0.2, 0.3), 80, "idle")
    reader.camera_tiebreak_at = 0.
    operator_anchor = {"odom_epoch": "ep-1", "odom_xy": [0.1, -0.2], "odom_yaw": 0.3,
                       "site_xy": [1.0, 1.0], "site_yaw": 0.0, "margin_m": .5, "yaw_margin": .5}
    def recalibrate_mid_call(candidates, odom_xy, odom_yaw):
        reader.anchor = operator_anchor
        return {"status": "confirmed", "checked": [], "winner": {
            "site_xy": [3.5, -0.3], "site_yaw": 1.3, "camera_id": "c1", "camera_name": "wendy-fb44",
        }}
    reader.camera_tiebreak_fn = recalibrate_mid_call
    assert reader.try_camera_tiebreak(3) is False
    assert reader.anchor is operator_anchor

    # Normal idle confirmation sets camera_tiebreak anchor and bumps epoch
    reader.anchor = None
    reader.camera_tiebreak_at = 0.
    reader.camera_tiebreak_fn = lambda cands, xy, yaw: {
        "status": "confirmed", "checked": [{"quality": 0.52, "present": True}],
        "winner": {"site_xy": [3.5, -0.3], "site_yaw": 1.3, "camera_id": "c1", "camera_name": "wendy-fb44"},
    }
    assert reader.try_camera_tiebreak(3) is True
    assert reader.anchor["source"] == "camera_tiebreak"
    assert reader.anchor["site_xy"] == [3.5, -0.3]
    assert reader.anchor["odom_epoch"] == "ep-1"
    assert reader.verified_view is None and reader.epoch == 4
    assert reader.last_camera_tiebreak["status"] == "confirmed"
    assert reader.last_camera_tiebreak["camera_name"] == "wendy-fb44"
    assert reader.last_camera_tiebreak["odom_epoch"] == "ep-1"


def _calibration_reader(anchor=None, engine_state="unsure", mode="idle", still_for=10.):
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.lock = Lock()
    reader.epoch = 3
    reader.aligned_epoch = 3
    reader.odom_epoch = "ep-1"
    reader.anchor = anchor
    reader.anchor_weak_since = None
    reader.last_anchor_release = None
    reader.verified_view = object()
    reader.still_at = time.monotonic() - still_for
    reader.camera_tiebreak_at = time.monotonic()   # cooldown active: Auto-calibrate must not wait for it
    reader.last_camera_tiebreak = None
    reader.state = ((0.1, -0.2, 0.3), 80, mode)
    reader.is_fresh = lambda: True
    reader.check_site = lambda request: None
    reader.alignment_checks = lambda: []
    reader.engine = SimpleNamespace(lock=Lock(), state=engine_state, last_fit=(None, 0.277, 0.224),
                                    confidence={"best": 0.277, "runner_up": 0.224}, source={"tall": [[0, 0]] * 900},
                                    last_candidates=[(0.277, {"yaw_rad": 0.0, "translation_xy_m": [0.45, -2.9]})])
    return reader


def _search_done(reader):
    """Stands in for the align loop: the whole-scan search for the new epoch has run."""
    def wait(_):
        reader.aligned_epoch = reader.epoch
    return wait


ANCHOR = {"odom_epoch": "ep-1", "odom_xy": [0, 0], "odom_yaw": 0., "site_xy": [8.19, -3.29], "site_yaw": 0.,
          "margin_m": .5, "yaw_margin": .5, "source": "camera_tiebreak", "camera_name": "xiao-esp32s3 / view A"}
CONFIRMED = {"status": "confirmed", "checked": [{"quality": 0.3, "present": True}],
             "winner": {"site_xy": [6.4, -4.3], "site_yaw": 1.3, "camera_id": "c1", "camera_name": "xiao-esp32s3 / view A"}}


def test_auto_calibrate_reports_verdict_and_anchors_only_on_camera_confirmation():
    reader = _calibration_reader()
    reader.camera_tiebreak_fn = lambda cands, xy, yaw: {"status": "wall_fit_weak", "winner": None, "checked": []}
    result = reader.auto_calibrate({}, wait=_search_done(reader))
    assert result["accepted"] is False and result["status"] == "wall_fit_weak" and result["released"] is False
    assert result["best_fit"] == 0.277 and result["min_fit"] == CAMERA_TIEBREAK_MIN_FIT
    assert reader.anchor is None

    reader.camera_tiebreak_fn = lambda cands, xy, yaw: CONFIRMED
    result = reader.auto_calibrate({}, wait=_search_done(reader))
    assert result["accepted"] is True and result["status"] == "confirmed"
    assert reader.anchor["source"] == "camera_tiebreak" and reader.anchor["site_xy"] == [6.4, -4.3]

    reader.state = ((0.1, -0.2, 0.3), 80, "going")
    with pytest.raises(G1Refusal):
        reader.auto_calibrate({}, wait=_search_done(reader))


def test_auto_calibrate_keeps_a_healthy_anchor():
    reader = _calibration_reader(anchor=dict(ANCHOR), engine_state="placed")
    reader.engine.confidence = {"best": .42, "runner_up": .20}
    reader.refresh_fit = lambda *args, **kwargs: False
    reader.camera_tiebreak_fn = lambda cands, xy, yaw: (_ for _ in ()).throw(AssertionError("no camera check needed"))
    result = reader.auto_calibrate({})
    assert result["accepted"] is True and result["status"] == "already_anchored" and result["released"] is False
    assert reader.anchor == ANCHOR and reader.epoch == 3 and reader.verified_view is not None


def test_auto_calibrate_replaces_a_stale_anchor_after_she_was_moved():
    # 4 Dec: anchored by xiao at (8.19, -3.29), then moved without her odometry following; walls matched nothing.
    reader = _calibration_reader(anchor=dict(ANCHOR), engine_state="unsure")
    seen = {}
    def tiebreak(cands, xy, yaw):
        seen["anchor_during_check"] = reader.anchor
        return CONFIRMED
    reader.camera_tiebreak_fn = tiebreak
    result = reader.auto_calibrate({}, wait=_search_done(reader))
    assert result["accepted"] is True and result["released"] is True
    assert seen["anchor_during_check"] is None, "the whole scan is searched, not the old window"
    assert reader.anchor["site_xy"] == [6.4, -4.3] and reader.verified_view is None
    assert reader.last_anchor_release["reason"] == "auto_calibrate"


def test_auto_calibrate_says_no_candidates_when_the_search_never_finishes():
    reader = _calibration_reader()
    reader.camera_tiebreak_fn = lambda cands, xy, yaw: CONFIRMED
    clock = [100.]
    def wait(seconds):
        clock[0] += 1.
    reader.still_at = 0.
    result = reader.auto_calibrate({}, wait=wait, clock=lambda: clock[0])
    assert result["accepted"] is False and result["status"] == "no_candidates" and reader.anchor is None


def test_a_stale_anchor_is_released_only_after_eight_still_seconds_of_unmatched_walls():
    reader = _calibration_reader(anchor=dict(ANCHOR), engine_state="unsure")
    t0 = time.monotonic()
    assert reader.release_stale_anchor(3, now=t0) is False            # starts the clock
    assert reader.release_stale_anchor(3, now=t0 + 7.9) is False
    assert reader.anchor == ANCHOR
    assert reader.release_stale_anchor(3, now=t0 + 8.1) is True
    assert reader.anchor is None and reader.verified_view is None and reader.epoch == 4
    assert reader.last_anchor_release["reason"] == "walls_no_longer_match"
    assert reader.last_anchor_release["anchor_source"] == "camera_tiebreak"
    assert reader.camera_tiebreak_at == 0., "the camera check may run straight away"


def test_a_blocked_view_walking_or_a_good_match_never_releases_the_anchor():
    for kwargs in ({"engine_state": "starting"},          # too few walls: someone is standing in front of her
                   {"engine_state": "placed"},            # walls match: nothing wrong
                   {"mode": "going"},                     # walking
                   {"still_for": 1.}):                    # only just stopped
        reader = _calibration_reader(anchor=dict(ANCHOR), **kwargs)
        t0 = time.monotonic()
        reader.release_stale_anchor(3, now=t0)
        assert reader.release_stale_anchor(3, now=t0 + 30.) is False, kwargs
        assert reader.anchor == ANCHOR
    reader = _calibration_reader(anchor=dict(ANCHOR), engine_state="unsure")
    t0 = time.monotonic()
    reader.release_stale_anchor(3, now=t0)
    reader.engine.state = "placed"                       # walls matched again in between: the clock restarts
    reader.release_stale_anchor(3, now=t0 + 5)
    reader.engine.state = "unsure"
    assert reader.release_stale_anchor(3, now=t0 + 10) is False
    assert reader.anchor == ANCHOR



def test_her_latest_scans_are_scored_unless_she_is_walking_anchored(monkeypatch):
    import g1_site_localization as module
    seen = []
    monkeypatch.setattr(module, "structural_cells", lambda scans: (seen.append(len(scans)) or ([], [])))
    reader = G1SiteLocalization.__new__(G1SiteLocalization)
    reader.lock = Lock()
    reader.samples = deque([np.zeros((1, 3))] * 90, maxlen=90)
    reader.trajectory = deque()
    reader.state = ((0., 0., 0.), 31, "idle")
    reader.odom_epoch = "ep-1"
    reader.is_fresh = lambda: True
    reader.anchor = None
    reader.source()                                     # unanchored: latest scans
    reader.anchor = {"odom_epoch": "ep-1"}
    reader.source()                                     # anchored, standing still: latest scans
    reader.state = ((0., 0., 0.), 31, "going")
    reader.source()                                     # anchored, walking: every scan
    reader.anchor = {"odom_epoch": "an earlier session"}
    reader.source()                                     # an old session's anchor counts as none
    n = module.PLACEMENT_SEARCH_SCANS
    assert seen == [n, n, 90, n]


HERE = {"yaw_rad": 0.0, "translation_xy_m": [6.6, -4.2]}      # puts odometry (0.1, -0.2) at (6.7, -4.4)
ELSEWHERE = {"yaw_rad": 0.0, "translation_xy_m": [3.4, 0.0]}


def _lidar_reader(best=.40, second=.30, **kwargs):
    reader = _calibration_reader(engine_state="placed", **kwargs)
    reader.lidar_anchor_vote = None
    reader.engine.last_fit = (HERE, best, second)
    return reader


def test_lidar_alone_anchors_only_after_an_agreeing_confirmation_search():
    reader = _lidar_reader()
    t0 = time.monotonic()
    search = lambda: [(.39, HERE), (.30, ELSEWHERE)]
    assert reader.try_lidar_anchor(3, now=t0, search=search) is False          # first: a vote only
    assert reader.try_lidar_anchor(3, now=t0 + 1., search=search) is False     # too soon to confirm
    assert reader.anchor is None
    assert reader.try_lidar_anchor(3, now=t0 + 2.5, search=search) is True
    assert reader.anchor["source"] == "lidar" and reader.anchor["fit"] == .39 and reader.anchor["lead"] == .09
    assert reader.anchor["site_xy"] == pytest.approx([6.7, -4.4]) and reader.epoch == 4


def test_lidar_alone_never_anchors_a_weak_unclear_disagreeing_or_moving_match():
    t0 = time.monotonic()
    cases = {
        "weak": (_lidar_reader(best=.34, second=.20), lambda: [(.34, HERE), (.20, ELSEWHERE)]),
        "look-alike (3 Dec: 0.561 vs 0.518)": (_lidar_reader(best=.561, second=.518), lambda: [(.561, HERE), (.518, ELSEWHERE)]),
        "confirmation elsewhere": (_lidar_reader(), lambda: [(.41, ELSEWHERE), (.30, HERE)]),
        "confirmation weak": (_lidar_reader(), lambda: [(.33, HERE), (.20, ELSEWHERE)]),
        "confirmation unclear": (_lidar_reader(), lambda: [(.40, HERE), (.35, ELSEWHERE)]),
        "walking": (_lidar_reader(mode="going"), lambda: [(.40, HERE), (.30, ELSEWHERE)]),
        "only just stopped": (_lidar_reader(still_for=2.), lambda: [(.40, HERE), (.30, ELSEWHERE)]),
    }
    for name, (reader, search) in cases.items():
        reader.try_lidar_anchor(3, now=t0, search=search)
        reader.try_lidar_anchor(3, now=t0 + 2.5, search=search)
        assert reader.anchor is None, name
    anchored = _lidar_reader(anchor=dict(ANCHOR))
    anchored.try_lidar_anchor(3, now=t0, search=lambda: [(.40, HERE)])
    assert anchored.try_lidar_anchor(3, now=t0 + 2.5, search=lambda: [(.40, HERE)]) is False
    assert anchored.anchor == ANCHOR, "an existing anchor is never replaced by this path"


def test_auto_calibrate_places_her_from_the_lidar_without_any_camera():
    reader = _lidar_reader()
    reader.camera_tiebreak_fn = None
    reader.whole_scan_search = lambda: [(.39, HERE), (.30, ELSEWHERE)]
    clock = [100.]
    def wait(seconds):
        reader.aligned_epoch = reader.epoch
        clock[0] += seconds
    reader.still_at = 0.
    result = reader.auto_calibrate({}, wait=wait, clock=lambda: clock[0])
    assert result["accepted"] is True and result["status"] == "lidar" and result["source"] == "lidar"
    assert result["best_fit"] == .39 and result["lead"] == .09 and result["min_fit"] == .35
    assert reader.anchor["source"] == "lidar"


def test_auto_calibrate_without_cameras_says_why_the_lidar_was_not_enough():
    for best, second, search, status in ((.20, .05, None, "wall_fit_weak"), (.30, .20, None, "lidar_ambiguous"),
                                         (.40, .36, None, "lidar_ambiguous"),
                                         (.40, .30, [(.41, ELSEWHERE), (.30, HERE)], "lidar_disagrees")):
        reader = _lidar_reader(best=best, second=second)
        reader.camera_tiebreak_fn = None
        reader.whole_scan_search = lambda search=search: search
        clock = [100.]
        def wait(seconds, reader=reader, clock=clock):
            reader.aligned_epoch = reader.epoch
            clock[0] += seconds
        reader.still_at = 0.
        result = reader.auto_calibrate({}, wait=wait, clock=lambda clock=clock: clock[0])
        assert result["accepted"] is False and result["status"] == status, (status, result)
        assert reader.anchor is None


def test_auto_calibrate_reports_accepted_when_the_automatic_check_anchors_her_meanwhile():
    reader = _lidar_reader()
    reader.camera_tiebreak_fn = None
    def search():
        # The background loop anchors her from the LiDAR while the button is confirming.
        with reader.lock:
            reader.anchor = {**ANCHOR, "site_xy": [6.72, -4.06], "source": "lidar", "fit": .402, "lead": .1}
            reader.epoch += 1
        return [(.40, HERE), (.30, ELSEWHERE)]
    reader.whole_scan_search = search
    clock = [100.]
    def wait(seconds):
        reader.aligned_epoch = reader.epoch
        clock[0] += seconds
    reader.still_at = 0.
    result = reader.auto_calibrate({}, wait=wait, clock=lambda: clock[0])
    assert result["accepted"] is True and result["status"] == "lidar" and result["source"] == "lidar"
    assert result["best_fit"] == .402


def test_a_clear_lidar_match_passes_the_same_rule_as_the_backend_walk_gate():
    from g1_site_localization import lidar_fit_verdict
    assert lidar_fit_verdict(.40, .10) is None                         # strong
    assert lidar_fit_verdict(.24, .11) is None                         # clear: 4 Dec, facing the lounge sofas
    assert lidar_fit_verdict(.30, .13) is None
    assert lidar_fit_verdict(.30, .20) == "lidar_ambiguous"            # not twice the runner-up
    assert lidar_fit_verdict(.21, .05) == "wall_fit_weak"              # below 0.22
    assert lidar_fit_verdict(.561, .518) == "lidar_ambiguous"          # 3 Dec look-alike
    assert lidar_fit_verdict(.10, .05) == "wall_fit_weak"


def test_lidar_alone_anchors_on_a_clear_match_facing_furniture():
    reader = _lidar_reader(best=.28, second=.13)
    t0 = time.monotonic()
    search = lambda: [(.25, HERE), (.11, ELSEWHERE)]
    reader.try_lidar_anchor(3, now=t0, search=search)
    assert reader.try_lidar_anchor(3, now=t0 + 2.5, search=search) is True
    assert reader.anchor["source"] == "lidar" and reader.anchor["fit"] == .25


def test_her_fit_is_re_scored_while_anchored_and_still():
    reader = _lidar_reader(anchor=dict(ANCHOR))
    reader.engine.transform = HERE
    reader.engine.confidence = {"best": .317, "runner_up": .243}       # from a search before she was moved
    reader.engine.field = SimpleNamespace(quality=lambda source, transform: .2)
    reader.source = lambda: {}
    t0 = time.monotonic()
    assert reader.refresh_fit(3, now=t0, search=lambda: [(.30, HERE), (.13, ELSEWHERE)]) is True
    assert reader.engine.confidence == {"best": .30, "runner_up": .13}
    assert reader.refresh_fit(3, now=t0 + 1, search=lambda: [(.30, HERE)]) is False    # not yet due
    # The fresh best spot is elsewhere: her placement's own score is shown against it, so the gate refuses.
    assert reader.refresh_fit(3, now=t0 + 6, search=lambda: [(.33, ELSEWHERE), (.2, HERE)]) is True
    assert reader.engine.confidence == {"best": .2, "runner_up": .33}
    walking = _lidar_reader(anchor=dict(ANCHOR), mode="going")
    walking.engine.transform = HERE
    assert walking.refresh_fit(3, now=t0, search=lambda: [(.3, HERE)]) is False


def test_auto_calibrate_replaces_a_placement_that_cannot_walk():
    # 4 Dec: held-pose anchor at the lounge, stale score 0.317 / 0.243 - placed but not walkable.
    reader = _lidar_reader(anchor={**ANCHOR, "source": "held_pose"}, best=.28, second=.13)
    reader.engine.confidence = {"best": .317, "runner_up": .243}
    reader.refresh_fit = lambda *args, **kwargs: False
    reader.camera_tiebreak_fn = None
    reader.whole_scan_search = lambda: [(.26, HERE), (.12, ELSEWHERE)]
    clock = [100.]
    def wait(seconds):
        reader.aligned_epoch = reader.epoch
        clock[0] += seconds
    reader.still_at = 0.
    result = reader.auto_calibrate({}, wait=wait, clock=lambda: clock[0])
    assert result["accepted"] is True and result["status"] == "lidar" and result["released"] is True
    assert reader.anchor["source"] == "lidar"


def test_the_runner_up_is_a_different_place_not_her_own_spot_nudged():
    reader = _lidar_reader(anchor=dict(ANCHOR))
    reader.engine.transform = HERE
    reader.engine.field = SimpleNamespace(quality=lambda source, transform: .2)
    reader.source = lambda: {}
    nudged = {"yaw_rad": 0.05, "translation_xy_m": [6.75, -4.1]}     # ~0.15 m and 3 deg from HERE: the same place
    t0 = time.monotonic()
    assert reader.refresh_fit(3, now=t0, search=lambda: [(.27, HERE), (.25, nudged), (.12, ELSEWHERE)]) is True
    assert reader.engine.confidence == {"best": .27, "runner_up": .12}
