import struct
from types import SimpleNamespace
import unittest
import numpy as np
from house.gaussians import GaussianRenderer,camera_pose,unproject

class GaussianTests(unittest.TestCase):
    def test_depth_occlusion_color_and_holes(self):
        data=b''
        for z,rgb in [(2,(255,0,0)),(3,(0,0,255))]:
            for x in np.linspace(-.4,.4,17):
                for y in np.linspace(-.4,.4,17):
                    data+=struct.pack('<3f3hH4B',x,y,z,0,0,-32767,800,*rgb,0)
        renderer=GaussianRenderer(SimpleNamespace(gaussians=data))
        rgb,depth,alpha=renderer.render(np.eye(4),[100,100,128,128],256,256)
        self.assertAlmostEqual(depth[128,128],2.,places=2)
        self.assertGreater(rgb[128,128,0],240)
        self.assertLess(rgb[128,128,2],20)
        self.assertEqual(depth[0,0],0)
        self.assertTrue(((alpha>=0)&(alpha<=1.00001)).all())
        indices,xyz=unproject(np.array([[128,128],[0,0]]),depth,[100,100,128,128],np.eye(4))
        np.testing.assert_array_equal(indices,[0]);np.testing.assert_allclose(xyz,[[0,0,2]],atol=.01)

    def test_archive_pose_coordinates_and_discontinuous_depth(self):
        t=camera_pose(1,2,1.3,0,.2,-1.5)
        np.testing.assert_allclose(t[:3,3],[1,-.2,-2])
        np.testing.assert_allclose(t[:3,:3].T@t[:3,:3],np.eye(3),atol=1e-12)
        self.assertAlmostEqual(np.linalg.det(t[:3,:3]),1)
        depth=np.ones((16,16),dtype=np.float32);depth[:,8:]=3
        keys,_=unproject(np.array([[7,7],[8,7]]),depth,[10,10,8,8],np.eye(4))
        self.assertEqual(len(keys),0)

if __name__=='__main__':unittest.main()
