import copy
import contextlib
import io
import json
from pathlib import Path
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from scenario_environment import changed_room, environment, validate
from transport_faults import CommandTransport, DelayQueue, validate as transport_options
from reliability_matrix import expand, summarize, main, trial_options


def room():
    return dict(step=.2, cells=[[0, 0], [1, 0], [2, 0]], boxes=[
        dict(name="desk", category="Desk", x=2., y=2., z=.5, a=0., size=[.5,.4,.5]),
        dict(name="chair", category="Chair", x=3., y=2., z=.4, a=0., size=[.2,.2,.4]),
        dict(name="wall", category="Wall", x=5., y=0., z=1., a=0., size=[.1,5.,1.])])


def spec():
    return dict(version=1, suites=[dict(name="comparison", command="localize", robot="g1", seeds=[1, 2],
                axes=dict(backend=["demo", "native"], noise=["baseline", "mild"], environment=[{}, {"desk_translation_m":1.}]))])


class EnvironmentTests(unittest.TestCase):
    def test_same_fixture_for_both_algorithms_and_original_immutable(self):
        original = room()
        before = copy.deepcopy(original)
        knobs = dict(desk_height_delta_m=.3, desk_translation_m=.5, furniture_remove_fraction=.5, clutter_count=2)
        first = changed_room(original, knobs, 42)
        self.assertEqual(first, changed_room(original, knobs, 42))
        self.assertEqual(original, before)
        self.assertNotEqual(first, changed_room(original, knobs, 43))
        self.assertEqual(first[0]["boxes"][-3], before["boxes"][-1])

    def test_height_changes_top_but_not_base(self):
        changed, report = changed_room(room(), {"desk_height_delta_m":.3}, 1)
        desk = changed["boxes"][0]
        self.assertAlmostEqual(desk["z"]-desk["size"][2], 0)
        self.assertAlmostEqual(desk["z"]+desk["size"][2], 1.3)
        self.assertEqual(report["reference_map"], "unchanged")

    def test_unsupported_and_invalid_knobs_fail(self):
        for value in ({"people":2}, {"desk_translation_m":float("nan")}, {"clutter_count":True}, {"furniture_fraction":1.1}):
            with self.assertRaises(ValueError):
                validate(value)
        with self.assertRaisesRegex(ValueError, "requires a Desk"):
            changed_room(dict(room(), boxes=[]), {"desk_height_delta_m":.3}, 0)

    def test_exception_restores_world_and_revokes_ownership(self):
        class Sim:
            def __init__(self, manifest=None):
                self.owner, self.epoch, self.model = None, 2, object()
                self.resets = 0
            def release(self, token): self.owner = None
            def reset(self): self.resets += 1
        original = Sim()
        runtime = SimpleNamespace(sim=original, visual_model=original.model, scene="original",
                                  sensor_noise="original noise", observation_generation=0,
                                  lock=threading.RLock(), observation_lock=threading.RLock(),
                                  ros_commands=SimpleNamespace(revoke=lambda:None))
        bench = SimpleNamespace(room=room(), runtime=runtime, lock=threading.RLock(),
                                cancel=threading.Event(), recording=False, restore=lambda:None)
        with patch.dict("sys.modules", {"room_robot":SimpleNamespace(RoomRobot=Sim)}), patch("robot_profile.module", return_value=SimpleNamespace(BrowserScene=lambda m: "new")):
            with self.assertRaisesRegex(RuntimeError, "test failure"):
                with environment(bench, {}, dict(environment={"desk_translation_m":.5}, seed=1)):
                    self.assertIsNot(runtime.sim, original)
                    runtime.sim.owner = "test lease"
                    raise RuntimeError("test failure")
        self.assertIs(runtime.sim, original)
        self.assertEqual(runtime.scene, "original")
        self.assertEqual(runtime.sensor_noise, "original noise")
        self.assertGreater(original.epoch, 2)
        self.assertEqual(original.resets, 1)


class TransportTests(unittest.TestCase):
    def setUp(self):
        self.now = 0.
        self.output = []
    def test_delays_copy_messages_and_preserve_stamp(self):
        q = DelayQueue(100, clock=lambda:self.now)
        message = {"stamp":42, "value":1}
        q.submit(self.output.append, message)
        message["value"] = 2
        q.flush()
        self.assertEqual(self.output, [])
        self.now = .1
        q.flush()
        self.assertEqual(self.output, [{"stamp":42, "value":1}])
    def test_stop_cancels_queued_motion(self):
        command = CommandTransport(lambda *v:self.output.append(v), transport_options({"command_latency_ms":100}), 1, .5, clock=lambda:self.now)
        command.send(.2, 0, 0)
        command.send(0, 0, 0)
        self.now = 1.
        command.tick()
        self.assertEqual(self.output, [(0.,0.,0.)])
    def test_expired_delayed_command_never_moves(self):
        command = CommandTransport(lambda *v:self.output.append(v), transport_options({"command_latency_ms":600}), 1, clock=lambda:self.now)
        command.send(.2, 0, 0)
        self.now = .6
        with self.assertRaisesRegex(ValueError, "expired"):
            command.tick()
        self.assertEqual(self.output, [(0.,0.,0.)])
    def test_network_delay_cannot_extend_a_short_search_lease(self):
        command = CommandTransport(lambda *v:self.output.append(v), transport_options({"command_latency_ms":200}), 1, clock=lambda:self.now)
        command.send(.2, 0, 0, expires_at=.1)
        self.now = .2
        with self.assertRaisesRegex(ValueError, "expired"):
            command.tick()
        self.assertEqual(self.output, [(0.,0.,0.)])

    def test_speed_scale_applied_at_delivery(self):
        command = CommandTransport(lambda *v:self.output.append(v), transport_options({}), 1, .5, clock=lambda:self.now)
        command.send(.2, 0, .4)
        self.assertEqual(self.output, [(.1,0.,.2)])

    def test_delayed_delivery_preserves_original_physics_deadline(self):
        deadlines = []
        command = CommandTransport(lambda *v:self.output.append(v), transport_options({"command_latency_ms":150}), 1,
                                   clock=lambda:self.now, leased_drive=lambda *v, expires_at:deadlines.append((v, expires_at)))
        command.send(.2, 0, 0, expires_at=.2)
        self.now = .19
        command.tick()
        self.assertEqual(deadlines, [((.2, 0., 0.), .2)])

    def test_expired_transport_cannot_accept_new_motion(self):
        command = CommandTransport(lambda *v:self.output.append(v), transport_options({"command_latency_ms":150}), 1,
                                   clock=lambda:self.now)
        command.send(.2, 0, 0, expires_at=.1)
        self.now = .15
        with self.assertRaisesRegex(ValueError, 'expired'):
            command.tick()
        with self.assertRaisesRegex(ValueError, 'authority expired'):
            command.send(.2, 0, 0, expires_at=.35)
        self.assertEqual(self.output, [(0., 0., 0.)])
    def test_queue_is_bounded_and_loss_is_repeatable(self):
        a, b = [DelayQueue(100, 25, .2, 12, limit=2, clock=lambda:self.now) for _ in range(2)]
        for q in (a,b):
            for i in range(30): q.submit(self.output.append, i)
        self.assertEqual(a.stats, b.stats)
        self.assertLessEqual(len(a.pending),2)
        self.assertGreater(a.stats["overflow"],0)
        self.assertGreater(a.stats["dropped"],0)


class MatrixTests(unittest.TestCase):
    def test_explicit_poses_are_independent_conditions_and_reach_task_requests(self):
        poses = [{"cell": [0, 0], "heading_deg": 75}, {"cell": [1, 4], "heading_deg": -110}]
        data = dict(version=1, suites=[dict(name="poses", command="localize", robot="g1", seeds=[0, 1],
                    axes=dict(strategy=["explore"], noise=["baseline", "mild"], pose=poses))])
        original = copy.deepcopy(data)
        rows = expand(data)
        self.assertEqual(len(rows), 8)
        self.assertEqual(len({r["case_id"] for r in rows}), 8)
        self.assertEqual(data, original)
        self.assertEqual({tuple(r["options"]["pose"]["cell"]) for r in rows}, {(0, 0), (1, 4)})
        for row in rows:
            request = trial_options(row)
            self.assertEqual(request["placement"], "manual")
            self.assertEqual(request["cell"], row["options"]["pose"]["cell"])
            self.assertEqual(request["heading_deg"], row["options"]["pose"]["heading_deg"])
            self.assertEqual(request["noise_seed"], row["seed"])
            self.assertNotIn("pose", request)
            request["cell"][0] = 999
            self.assertNotEqual(request["cell"], row["options"]["pose"]["cell"])
        poses[0]["cell"][0] = 999
        self.assertEqual(rows[0]["options"]["pose"]["cell"], [0, 0])

    def test_invalid_or_ambiguous_explicit_pose_is_rejected(self):
        invalid = [None, {}, {"cell": [0, 0]}, {"cell": [True, 0], "heading_deg": 0},
                   {"cell": [0, .5], "heading_deg": 0}, {"cell": [0, 0], "heading_deg": float("nan")},
                   {"cell": [0, 0], "heading_deg": 181}, {"cell": [0, 0], "heading_deg": False},
                   {"cell": [0, 0], "heading_deg": 0, "fallback": True}]
        for pose in invalid:
            data = spec()
            data["suites"][0]["axes"]["pose"] = [pose]
            with self.subTest(pose=pose), self.assertRaises(ValueError):
                expand(data)
        for placement in ("random", "auto"):
            data = spec()
            data["suites"][0]["axes"].update(placement=[placement], pose=[{"cell": [0, 0], "heading_deg": 75}])
            with self.assertRaisesRegex(ValueError, "cannot be rerolled"):
                expand(data)
        data = spec()
        data["suites"][0]["axes"]["placement"] = ["manual"]
        with self.assertRaisesRegex(ValueError, "requires an explicit pose"):
            expand(data)

    def test_explicit_auto_is_preserved_and_legacy_default_remains_random(self):
        row = expand(spec())[0]
        self.assertNotIn("placement", row["options"])
        self.assertEqual(trial_options(row)["placement"], "random")
        data = spec()
        data["suites"][0]["axes"]["placement"] = ["auto"]
        self.assertEqual(trial_options(expand(data)[0])["placement"], "auto")

    def test_cartesian_expansion_pairs_seeds_and_has_stable_ids(self):
        rows = expand(spec())
        self.assertEqual(len(rows),16)
        self.assertEqual(rows,expand(spec()))
        for backend in ("demo", "native"):
            self.assertEqual(sorted(r["seed"] for r in rows if r["options"]["backend"]==backend), [1]*4+[2]*4)
    def test_rejects_unavailable_algorithm_and_noop_motion_axis(self):
        data = spec()
        data["suites"][0]["robot"] = "go2"
        with self.assertRaises(ValueError): expand(data)
        data = spec()
        data["suites"][0]["axes"]["speed_scale"] = [.5]
        with self.assertRaisesRegex(ValueError,"moving strategy"): expand(data)
    def test_summary_does_not_hide_wrong_confidence_or_missing_measurements(self):
        case = expand(spec())[0]
        rows = [dict(case=case, result=r) for r in [
            dict(success=True, confident=True, localization_passed=True, position_error_m=.01, estimator_revision="abc"),
            dict(success=False, confident=True, localization_passed=False, position_error_m=2.),
            dict(success=False, failure_kind="setup_failed"), dict(status="stopped", success=False)]]
        result = summarize(rows)["groups"][0]
        self.assertEqual(result["pass_rate"], .25)
        self.assertEqual(result["estimator_revisions"], ["abc"])
        self.assertEqual(result["outcomes"],dict(passed=1, confident_wrong=1, setup_failed=1, stopped=1))
        self.assertEqual(result["metrics"]["position_error_m"]["n"],2)
        self.assertEqual(result["metrics"]["heading_error_deg"]["p95"],None)
    def test_shipped_matrix_expands(self):
        data=json.loads(Path(__file__).with_name("reliability-matrix.json").read_text())
        rows=expand(data)
        self.assertEqual(len(rows),690)
        baseline=copy.deepcopy(data)
        baseline.pop("coverage")
        baseline["suites"]=baseline["suites"][:4]
        self.assertEqual(rows[:440],expand(baseline))
        self.assertEqual(len(data["coverage"]),52)
        self.assertEqual(sum(r["id"].startswith("history-") for r in data["coverage"]),46)

    def test_requirements_cannot_claim_passes_or_unknown_runnable_suites(self):
        data=json.loads(Path(__file__).with_name("reliability-matrix.json").read_text())
        for field,value in (("status","passed"),("suites",["nonexistent"]),("expected","")):
            broken=copy.deepcopy(data)
            broken["coverage"][0][field]=value
            with self.assertRaises(ValueError): expand(broken)
        broken=copy.deepcopy(data)
        broken["coverage"].append(broken["coverage"][0])
        with self.assertRaisesRegex(ValueError,"Duplicate coverage ID"): expand(broken)

    def test_coverage_listing_never_contacts_workbench(self):
        matrix=str(Path(__file__).with_name("reliability-matrix.json"))
        output=io.StringIO()
        with patch("sys.argv",["matrix",matrix,"--coverage"]), patch("benchmark.request") as request, contextlib.redirect_stdout(output):
            self.assertEqual(main(),0)
        request.assert_not_called()
        self.assertEqual(len(json.loads(output.getvalue())["requirements"]),52)
        with patch("sys.argv",["matrix",matrix,"--coverage","--run"]), patch("benchmark.request") as request, contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit) as result: main()
        self.assertEqual(result.exception.code,2)
        request.assert_not_called()


if __name__ == "__main__":
    unittest.main()
