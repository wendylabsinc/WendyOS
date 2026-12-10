"""Regression cases for room-coordinate placement and source-bound intrinsics."""
from types import SimpleNamespace
import threading
import unittest
from unittest.mock import patch

import numpy as np

from people_projection import FloorProjection, scaled_lens, undistort
from service import Predictor, Unavailable


def plane(z, category, right=2.):
    return dict(category=category, vertices=[[-2,-2,z],[right,-2,z],[right,2,z],[-2,2,z]],
                triangles=[[0,1,2],[0,2,3]])


class PeopleProjectionTests(unittest.TestCase):
    def setUp(self):
        self.pose = dict(position_m=[0,0,2], right=[1,0,0], down=[0,-1,0], forward=[0,0,-1])
        self.person = dict(score=.8,left_ankle=dict(x=45,y=50,confidence=.8),right_ankle=dict(x=55,y=50,confidence=.8))
        self.prediction = dict(image_width=100,image_height=100,detections=[self.person])
        self.lens = dict(width=200,height=200,nominal_horizontal_fov_deg=90)
        self.room = FloorProjection(dict(meshes=[plane(0,"Floor")]))

    def test_scanned_floor_and_occlusion(self):
        positions, source = self.room.positions(self.pose,self.prediction,self.lens)
        np.testing.assert_allclose(positions,[[0,0,0]],atol=1e-8)
        self.assertEqual(source, "nominal")
        for meshes in ([plane(0,"Floor"),plane(1,"Table")],
                       [plane(0,"Floor"),plane(1,"Table",right=0)]):
            room = FloorProjection(dict(meshes=meshes))
            self.assertEqual(room.positions(self.pose,self.prediction,self.lens)[0],[])
        self.assertIsNone(self.room.hit(np.array([0.,0.,2.]),np.array([1.,0.,.1])))
        self.assertIsNone(self.room.hit(np.array([5.,0.,2.]),np.array([0.,0.,-1.])))

    def test_ankles_and_empty_frame(self):
        self.person["right_ankle"]["confidence"] = .1
        self.assertEqual(self.room.positions(self.pose,self.prediction,self.lens)[0],[])
        self.prediction["detections"] = []
        self.assertEqual(self.room.positions(self.pose,self.prediction,self.lens)[0],[])

    def test_measured_source_scales_and_distortion(self):
        self.lens["measured"] = True
        with self.assertRaises(ValueError):
            scaled_lens(self.lens,100,100)
        self.lens["profile"] = dict(width=200,height=200,intrinsics=[150,148,103,98],distortion=[.2,0,0,0,0])
        fx,fy,cx,cy,d,source = scaled_lens(self.lens,100,100)
        self.assertEqual((fx,fy,cx,cy,source),(75,74,51.5,49,"measured_checkerboard"))
        np.testing.assert_allclose(undistort(.525,0,d),(.5,0),atol=2e-6)

    def test_one_jpeg_for_both_models_and_source_expiry(self):
        geometry = dict(method="aliked_lightglue_gaussian_pnp", status="estimated",
                        solver_reason=0, matches=20, inliers=14,
                        world_from_camera=[[1,0,0,0],[0,0,-1,2],[0,1,0,0],[0,0,0,1]])
        frame = (("run",42,100.),8.,"data:image/jpeg;base64,YWJj",self.lens,geometry)
        calls = []
        def estimate_pose(jpeg):
            calls.append(("pose",jpeg))
            return self.pose
        def estimate_people(jpeg):
            calls.append(("people",jpeg))
            return self.prediction
        helper = Predictor.__new__(Predictor)
        helper.__dict__.update(lock=threading.Lock(), people_lock=threading.Lock(), people_key=None, frame=lambda:frame, cached_key=None, infer=estimate_pose,
                                 camera=dict(id="cam",source="sensor",room_sha256="hash"),meta=dict(frame="room"),
                                 detector=SimpleNamespace(infer=estimate_people),floor_projection=self.room)
        with patch("service.time.time",return_value=106):
            first = Predictor.estimate(helper,people=True)
            again = Predictor.estimate(helper,people=True)
        self.assertEqual(first,again)
        self.assertEqual(calls,[("pose",b"abc"),("people",b"abc")])
        self.assertEqual(first["captured_at"],100.)
        self.assertEqual(first["expires_at"],108.)
        with patch("service.time.time",return_value=108.):
            with self.assertRaises(Unavailable):
                Predictor.estimate(helper,people=True)
