import json
from pathlib import Path
import tempfile
import unittest
import numpy as np
import cv2
from house.calibration import Calibration
from house.landmarks import camera_lens

class CalibrationTests(unittest.TestCase):
    def test_scaled_measured_intrinsics_preserve_distortion_and_reject_crop(self):
        profile = dict(measured_calibration=True,width=2048,height=1536,
                       intrinsics=[1100,1100,1010,760],distortion=[-.1,.02,0,0,0])
        full, measured = camera_lens(profile,2048,1536)
        half, _ = camera_lens(profile,1024,768)
        self.assertTrue(measured)
        np.testing.assert_allclose(full[:4],half[:4]*2)
        np.testing.assert_array_equal(full[4:],half[4:])
        self.assertIsNone(camera_lens(profile,1280,720)[0])
        self.assertIsNone(camera_lens(dict(profile,intrinsics=[float('nan')]*4),2048,1536)[0])

    def test_varied_projected_checkerboards_recover_known_lens(self):
        with tempfile.TemporaryDirectory() as folder:
            path=Path(folder)/'lens.json';c=Calibration(path);c.start()
            width,height=960,720
            K=np.array([[700.,0,480],[0,700,360],[0,0,1.]])
            rng=np.random.default_rng(42)
            pattern=np.full((600,450),255,np.uint8)
            for y in range(10):
                for x in range(7):
                    if (x+y)%2==0:pattern[50+y*50:100+y*50,50+x*50:100+x*50]=0
            square=np.float64([[-2,-2,0],[7,-2,0],[7,10,0],[-2,10,0]])
            source=np.float32([[0,0],[449,0],[449,599],[0,599]])
            for _ in range(50):
                u,v,z=rng.uniform(240,720),rng.uniform(200,520),rng.uniform(13,18)
                rotation=rng.uniform([-.7,-.7,-.3],[.7,.7,.3])
                matrix=cv2.Rodrigues(rotation)[0]
                translation=np.float64([(u-480)*z/700,(v-360)*z/700,z])-matrix@np.array([2.5,4,0])
                target=cv2.projectPoints(square,rotation,translation,K,np.zeros(5))[0].reshape(-1,2).astype(np.float32)
                image=cv2.warpPerspective(pattern,cv2.getPerspectiveTransform(source,target),(width,height),borderValue=255)
                c.observe(cv2.cvtColor(image,cv2.COLOR_GRAY2RGB),'synthetic-test')
            c.solve();c.worker.join(15)
            self.assertEqual(c.snapshot()['state'],'calibrated')
            lens=json.loads(path.read_text())
            np.testing.assert_allclose(lens['intrinsics'],[700,700,480,360],atol=5)
            self.assertLess(lens['validation_rms_px'],.5)
            self.assertEqual(lens['source'],'synthetic-test')
            self.assertTrue(list((Path(folder)/'camera-calibration').glob('*.json')))
            c.cancel()

    def test_blank_duplicate_and_source_change_cannot_overwrite_saved_lens(self):
        with tempfile.TemporaryDirectory() as folder:
            path=Path(folder)/'lens.json';path.write_text('{"previous":true}')
            c=Calibration(path);c.start()
            c.observe(np.full((600,450,3),255,dtype=np.uint8),'camera-a')
            self.assertEqual(c.snapshot()['views'],0)
            pattern=np.full((600,450,3),255,dtype=np.uint8)
            for y in range(10):
                for x in range(7):
                    if (x+y)%2==0:pattern[50+y*50:100+y*50,50+x*50:100+x*50]=0
            c.observe(pattern,'camera-a');c.observe(pattern,'camera-a')
            self.assertEqual(c.snapshot()['views'],1)
            with self.assertRaises(ValueError):c.solve()
            self.assertEqual(json.loads(path.read_text()),{'previous':True})
            c.observe(pattern,'camera-b')
            self.assertEqual(c.snapshot()['state'],'failed')
            c.cancel()
            self.assertEqual(json.loads(path.read_text()),{'previous':True})

if __name__=='__main__':unittest.main()
