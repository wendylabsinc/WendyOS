"""Regression checks for the two coordinate frames and the live-frame boundary."""
import copy
import io
import math
import unittest
from unittest.mock import patch
from urllib.error import HTTPError

import numpy as np
from PIL import Image

from service import Predictor, Unavailable, Unverified, decode_pose, image_support, scan_support, select_frame, verify_geometry


class PoseTests(unittest.TestCase):
    def test_native_rejections_reach_operator_without_publishing_a_pose(self):
        # A real informative exposure passed consensus (9/17) but independently
        # held-out room landmarks rejected its pose; it must stay unverified.
        row = dict(status="uncertain", method="aliked_lightglue_gaussian_pnp", matches=17, inliers=9)
        predictor = Predictor.__new__(Predictor)
        predictor.meta, predictor.camera = dict(frame="site/revision"), dict(id="fixed", source="src", room_sha256="hash")
        for reason, code in ((3,"insufficient_image_coverage"), (4,"lens_fit_failed"), (5,"held_out_geometry_failed"),
                             (6,"geometry_solver_failed"), (7,"insufficient_depth_variation"),
                             (8,"ambiguous_camera_distance"), (9,"uncertain_camera_position")):
            evidence = dict(row, solver_reason=reason)
            predictor.frame = lambda: (("run",198,100.),8.,"jpeg",{},evidence)
            with self.subTest(reason=reason), patch("service.time.time", return_value=102.):
                for people in (False, True):
                    result = predictor.estimate(people)
                    self.assertEqual((result["status"], result["reason_code"]), ("unverified",code))
                    self.assertFalse({"pose","positions","preview"} & result.keys())
                    if reason == 5:
                        self.assertIn("9 of 17",result["reason"])
        for evidence, code in ((dict(row, inliers=0, matches=3, raw_matches=21, depth_matches=3, solver_reason=1),
                                "insufficient_scan_depth"),
                               (dict(row, solver_reason=0, reason="Multiple reference views give conflicting poses."),
                                "conflicting_references")):
            with self.assertRaises(Unverified) as error:
                scan_support(evidence)
            self.assertEqual(error.exception.code,code)

    def test_preview_reads_only_the_capture_and_falls_back_on_legacy_house(self):
        predictor = Predictor.__new__(Predictor)
        predictor.url = "http://localhost/api/vision"
        predictor.preview_url = predictor.url + "/frame"
        predictor.preview_retry_at = 0
        predictor.camera, predictor.meta = {}, {}
        missing = HTTPError(predictor.preview_url, 404, "Not found", {}, None)
        with patch("service.select_frame", return_value="sample"), patch("service.urlopen", side_effect=[
                io.BytesIO(b'{"live_capture":{}}'), missing, io.BytesIO(b'{}'), io.BytesIO(b'{}')]) as open_url:
            self.assertEqual(predictor.snapshot(True), ("sample", True))
            self.assertEqual(predictor.snapshot(True), ("sample", False))
            predictor.snapshot(True)
        self.assertEqual([call.args[0] for call in open_url.call_args_list],
                         [predictor.preview_url, predictor.preview_url, predictor.url, predictor.url])

    def test_room_evidence_and_coordinate_agreement(self):
        candidate = dict(matches=20, inliers=14, solver_reason=5)
        row = dict(candidate, status="uncertain", method="aliked_lightglue_gaussian_pnp",
                   candidates=[dict(candidate, reference=7), dict(candidate, reference=9)])
        for change in ({}, dict(inliers=0), dict(matches=80, inliers=14),
                       dict(candidates=[dict(candidate, reference=7)]*2),
                       dict(solver_reason=8), dict(solver_reason=0)):
            with self.assertRaises(Unverified):
                scan_support(dict(row, **change))
        clustered = dict(candidate, solver_reason=3)
        with self.assertRaises(Unverified) as error:
            scan_support(dict(row, solver_reason=3, candidates=[dict(clustered, reference=i) for i in range(3)]))
        self.assertEqual(error.exception.code, "insufficient_image_coverage")
        # SiteLocalization writes column-major camera axes and position. House
        # converts that flat result to nested matrix rows before JSON encoding.
        native = [0,0,1,0, 1,0,0,0, 0,1,0,0, 1.75,2.,-3.,1]
        solved = dict(row, status="estimated", solver_reason=0,
                      world_from_camera=np.array(native).reshape(4,4,order="F").tolist())
        self.assertEqual(scan_support(solved)["support"], "solved_geometry")
        pose = dict(right=[0,-1,0], down=[1,0,0], forward=[0,0,1], position_m=[1.75,3.,2.])
        self.assertEqual(verify_geometry(solved,pose)["position_difference_m"], 0.)
        with self.assertRaises(Unverified) as error:
            verify_geometry(solved,dict(pose, position_m=[2,0,0]))
        self.assertEqual(error.exception.code, "pose_disagreement")

    def test_featureless_and_repeated_walls_are_rejected(self):
        plain = np.full((48,64),160,np.uint8)
        one_edge = plain.copy()
        one_edge[:,32:] = 20
        rng = np.random.default_rng(42)
        tile = rng.integers(10,220,(8,8),dtype=np.uint8)
        for wall in (plain, one_edge, np.tile(tile,(6,8))):
            with self.assertRaises(Unverified) as error:
                image_support(Image.fromarray(wall))
            self.assertEqual(error.exception.code, "insufficient_image_detail")
        image_support(Image.fromarray(rng.integers(0,240,(48,64),dtype=np.uint8)))

    def test_no_geometry_withholds_camera_and_people(self):
        predictor = Predictor.__new__(Predictor)
        predictor.meta, predictor.camera = dict(frame="site/revision"), dict(id="fixed",source="src",room_sha256="hash")
        row = dict(method="aliked_lightglue_gaussian_pnp", matches=45, inliers=0, solver_reason=2)
        predictor.frame = lambda: (("run",3,100.),8.,"jpeg",{},row)
        with patch("service.time.time",return_value=102.):
            for people in (False,True):
                result = predictor.estimate(people)
                self.assertEqual((result["status"],result["reason_code"],result["sequence"]),
                                 ("unverified","insufficient_scan_matches",3))
                self.assertFalse({"pose","positions","preview"} & result.keys())

    def test_processed_evidence_and_pixels_come_from_same_capture(self):
        cam = dict(id="fixed",source="src",room_sha256="hash")
        meta = dict(frame="site/revision",archive_sha256="archive")
        old = dict(id="fixed",source="src",frame=meta["frame"],origin="live",run_id="run",
                   status="uncertain",sequence=9,captured_at=100.,matches=13,inliers=8)
        raw = dict(old,sequence=15,captured_at=101.,preview="data:image/jpeg;base64,bmV3")
        body = dict(live=True,status="ready",site=dict(coordinate_frame=meta["frame"],model_sha256="hash",
                    archive_sha256="archive"),max_frame_age_seconds=8.,cameras=[old],live_capture=raw,
                    images={"fixed":"data:image/jpeg;base64,b2xk"})
        sample = select_frame(body,cam,meta,102.)
        self.assertEqual((sample[0],sample[2],sample[4]["matches"]),(("run",9,100.),body["images"]["fixed"],13))
        self.assertEqual(select_frame(body,cam,meta,102.,True)[0],("run",15,101.))
        for changed in (dict(raw, run_id="new"),dict(raw, source="other"),dict(raw, sequence=8)):
            with self.assertRaises(Unavailable):
                select_frame(dict(body,live_capture=changed),cam,meta,102.)
        with self.assertRaises(Unavailable):
            select_frame(body,cam,meta,108.)

    def test_roll_and_coordinate_conversion(self):
        # A camera facing scan +X with 30 degrees of clockwise camera-axis roll.
        angle = math.radians(30)
        right = [0, -math.sin(angle), math.cos(angle)]
        down = [0, -math.cos(angle), -math.sin(angle)]
        heads = np.tile([1, 2, 3, *right, *down], (3, 1))
        pose = decode_pose(heads, -.5)
        self.assertEqual(pose["position_m"], [1, -3, 2])
        self.assertEqual(pose["height_above_floor_m"], 2.5)
        np.testing.assert_allclose(pose["forward"], [1, 0, 0], atol=1e-6)
        np.testing.assert_allclose([pose["heading_deg"], pose["pitch_deg"], pose["roll_deg"]], [0, 0, 30], atol=1e-5)

    def test_degenerate_basis(self):
        with self.assertRaises(Unavailable):
            decode_pose(np.ones((3, 9)), 0)

    def test_live_binding(self):
        meta = {"frame":"site/revision", "archive_sha256":"bank-archive"}
        camera = {"id":"cam", "source":"paired-source", "room_sha256":"mesh"}
        snapshot = dict(live=True, status="ready", max_frame_age_seconds=10,
                        site=dict(coordinate_frame="site/revision", model_sha256="mesh", archive_sha256="bank-archive"),
                        images={"cam":"data:image/jpeg;base64,abc"}, cameras=[
                           dict(id="cam", source="paired-source", status="uncertain", origin="live", frame="site/revision",
                                sequence=3, run_id="run", captured_at=100.)])
        self.assertEqual(select_frame(snapshot, camera, meta, 101.)[0], ("run", 3, 100.))
        for now in (99., 110., float("nan")):
            with self.assertRaises(Unavailable):
                select_frame(snapshot, camera, meta, now)
        for key, value in (("source", "other"), ("origin", "rendered"), ("status", "stale"), ("frame", "other")):
            changed = copy.deepcopy(snapshot)
            changed["cameras"][0][key] = value
            with self.assertRaises(Unavailable):
                select_frame(changed, camera, meta, 101.)
        for key in ("coordinate_frame", "model_sha256", "archive_sha256"):
            changed = copy.deepcopy(snapshot)
            changed["site"][key] = "other"
            with self.assertRaises(Unavailable):
                select_frame(changed, camera, meta, 101.)
        with self.assertRaises(Unavailable):
            select_frame(dict(snapshot, calibration={"state":"collecting"}), camera, meta, 101.)

    def test_preview_precedes_inference_and_requires_an_atomic_identity(self):
        meta = {"frame":"site/revision", "archive_sha256":"bank"}
        camera = {"id":"fixed","source":"bound","room_sha256":"mesh"}
        row = dict(id="fixed",source="bound",origin="live",status="observing",frame=meta["frame"],run_id="run",
                   sequence=30,captured_at=100.,preview="data:image/jpeg;base64,YQ==")
        body = dict(live_capture=row, status="loading", live=True, max_frame_age_seconds=10,
                    site=dict(coordinate_frame="site/revision",model_sha256="mesh",archive_sha256="bank"),
                    calibration={"state":"collecting"})
        predictor=Predictor.__new__(Predictor)
        predictor.meta,predictor.camera=meta,camera
        reads=[]
        def sample(allow_calibration):
            reads.append(allow_calibration)
            return select_frame(body,camera,meta,101.,allow_calibration),True
        predictor.snapshot=sample
        with patch("service.time.time",return_value=101.):
            result=predictor.preview()
        self.assertEqual(reads,[True])
        self.assertEqual((result["status"],result["captured_at"],result["expires_at"],result["preview"]),
                         ("observing",100.,110.,row["preview"]))
        with self.assertRaises(Unavailable):
            select_frame(body,camera,meta,102.)
        with self.assertRaises(Unavailable):
            select_frame(dict(body,live_capture=dict(row,source="other")),camera,meta,102.,True)


if __name__ == "__main__":
    unittest.main()
