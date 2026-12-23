import base64
import hashlib
import io
import threading
import unittest
from unittest.mock import MagicMock, patch

import numpy as np
from PIL import Image

from service import Predictor, Unavailable, ml_display_calibration


class DisplayPoseTests(unittest.TestCase):
    def setUp(self):
        self.p = Predictor.__new__(Predictor)
        self.p.meta = dict(frame="site/revision", model_sha256="model", archive_sha256="archive",
                           bank_sha256="references", floor=-1., image_size=[160,120])
        self.p.camera = dict(id="camera-02", source="paired-camera", room_sha256="room", display_pose_mode="ml_only")
        self.cal = dict(schema="wendy.camera-ml-display.v1", frame="site/revision", model_sha256="model",
                        archive_sha256="archive", bank_sha256="references", room_sha256="room", camera="camera-02",
                        source="paired-camera", min_room_similarity=.75, max_head_spread_m=.2, max_head_spread_deg=5.,
                        validation_samples=60, validation_tiles=6)
        self.p.meta["display_calibration"] = self.cal
        self.outputs = {"heads", "room_similarity"}
        self.p.display_calibration = ml_display_calibration(self.p.meta, self.p.camera, self.outputs)
        self.p.display_key = self.p.display_result = None
        self.p.lock = threading.Lock()
        self.p.model = MagicMock()
        self.heads = np.tile([0.,1.,0.,1.,0.,0.,0.,1.,0.], (1,3,1))
        self.p.model.run.return_value = (self.heads, np.array([.75]))
        pattern = Image.fromarray(np.random.default_rng(42).integers(0,256,(48,64,3), dtype=np.uint8))
        self.image = pattern.resize((640,480), Image.Resampling.BICUBIC)
        self.bind(self.image)

    def bind(self, image):
        encoded = io.BytesIO()
        image.save(encoded, format="JPEG")
        self.original = encoded.getvalue()
        self.row = dict(status="observing", preview="data:image/jpeg;base64," + base64.b64encode(self.original).decode(),
                        source_jpeg_sha256=hashlib.sha256(self.original).hexdigest())
        self.p.frame = MagicMock(return_value=(("run",49,100.),8.,self.row["preview"],{},self.row))

    def test_only_calibration_for_this_exact_model_bank_camera_and_room(self):
        self.assertIs(self.p.display_calibration,self.cal)
        for field in ("source","camera","model_sha256","archive_sha256","bank_sha256","room_sha256","frame",
                      "schema","min_room_similarity","max_head_spread_m","max_head_spread_deg","validation_samples",
                      "validation_tiles"):
            with self.subTest(field=field):
                wrong = dict(self.cal)
                wrong.pop(field)
                self.assertIsNone(ml_display_calibration(dict(self.p.meta,display_calibration=wrong),self.p.camera,self.outputs))
        for patch_ in (dict(source="unpaired"),dict(model_sha256="old"),dict(min_room_similarity=float("nan")),
                       dict(max_head_spread_deg=999),dict(validation_tiles=1),dict(validation_samples=1)):
            self.assertIsNone(ml_display_calibration(dict(self.p.meta,display_calibration=dict(self.cal,**patch_)),
                                                     self.p.camera,self.outputs))
        self.assertIsNone(ml_display_calibration(self.p.meta,self.p.camera,{"heads"}))

    def test_display_labels_prediction_and_uses_same_source_bytes_without_geometry(self):
        with patch("service.time.time",return_value=102.):
            result = self.p.estimate()
            self.assertEqual(self.p.estimate(),result)
        self.p.frame.assert_called_with(allow_calibration=True)
        self.p.model.run.assert_called_once()
        outputs, inputs = self.p.model.run.call_args.args
        self.assertEqual(outputs,["heads","room_similarity"])
        self.assertEqual(inputs["rgb"].shape,(1,3,120,160))
        self.assertEqual((result["status"],result["pose_mode"],result["sequence"]),("estimate","ml_only",49))
        self.assertFalse(result["physical_accuracy_measured"])
        self.assertEqual(result["input_jpeg_sha256"],self.row["source_jpeg_sha256"])
        self.assertEqual(result["pose"]["position_m"],[0.,0.,1.])
        with Image.open(io.BytesIO(base64.b64decode(result["preview"].split(",")[1]))) as preview:
            self.assertEqual(preview.size,(480,360))

    def test_model_only_display_never_enables_people_or_geometry_by_default(self):
        bad = dict(method="aliked_lightglue_gaussian_pnp",matches=0,inliers=0)
        self.p.frame.return_value = (("run",7,100.),8.,"data:image/jpeg;base64,",{},bad)
        with patch("service.time.time",return_value=103.):
            people = self.p.estimate(people=True)
            self.p.camera.pop("display_pose_mode")
            anchored = self.p.estimate()
        for result in (people,anchored):
            self.assertEqual(result["status"],"unverified")
            self.assertFalse({"pose","positions","pose_mode"} & result.keys())
        self.p.model.run.assert_not_called()

    def test_abstains_for_unfamiliar_wall_and_disagreement(self):
        wall = Image.new("RGB",(640,480),"white")
        uncertain = self.heads.copy()
        uncertain[0,0,0] += 2
        rotated = self.heads.copy()
        rotated[0,0,3:] = [0,1,0,-1,0,0]
        for image,heads,score,reason in (
                (self.image,self.heads,.749,"ml_room_similarity_low"),
                (self.image,uncertain,.9,"ml_pose_uncertain"),
                (self.image,rotated,.9,"ml_pose_uncertain"),
                (self.image,self.heads,float("nan"),"ml_result_invalid"),
                (wall,self.heads,.99,"insufficient_image_detail")):
            with self.subTest(reason=reason):
                self.p.display_key = None
                self.bind(image)
                self.p.model.run.return_value = (heads,np.array([score]))
                with patch("service.time.time",return_value=102.):
                    result = self.p.estimate()
                self.assertEqual((result["status"],result["pose_mode"],result["reason_code"]),("unverified","ml_only",reason))
                self.assertNotIn("pose",result)
                self.assertNotIn("preview",result)

    def test_missing_calibration_capture_mismatch_and_expiry(self):
        with patch("service.time.time",return_value=102.):
            self.p.display_calibration = None
            self.assertEqual(self.p.estimate()["reason_code"],"ml_calibration_unavailable")
            self.p.model.run.assert_not_called()
            self.row["source_jpeg_sha256"] = "0"*64
            with self.assertRaises(Unavailable):
                self.p.estimate()
        self.bind(self.image)
        with patch("service.time.time",return_value=108.), self.assertRaises(Unavailable):
            self.p.estimate()
