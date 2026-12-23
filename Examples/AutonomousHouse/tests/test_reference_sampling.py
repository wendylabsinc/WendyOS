import unittest
import numpy as np
from house.site import SiteScene
from house.reference_sampling import RECIPE, wall_samples, reference_samples, sample_pose, validation_pose


def room():
    walls=[]
    def face(name, a, b, low=0, high=2.7):
        walls.append(dict(id=name,category='Wall',vertices=[[*a,low],[*b,low],[*b,high],[*a,high]],triangles=[[0,1,2],[0,2,3]]))
    face('west-lower',(-3,-2),(-3,-.4))
    face('west-upper',(-3,.4),(-3,2))
    face('west-lintel',(-3,-.4),(-3,.4),2.2)
    face('east',(3,-2),(3,2))
    face('north',(-3,2),(3,2))
    face('south',(-3,-2),(3,-2))
    floor=dict(category='Floor',vertices=[[-3,-2,0],[3,-2,0],[3,2,0],[-3,2,0]],triangles=[[0,1,2],[0,2,3]])
    boxes=[dict(x=-3.08,y=0,z=1.35,a=0,size=[.08,2,1.35]),
           dict(x=3.08,y=0,z=1.35,a=0,size=[.08,2,1.35]),
           dict(x=0,y=-2.08,z=1.35,a=0,size=[3,.08,1.35]),
           dict(x=0,y=2.08,z=1.35,a=0,size=[3,.08,1.35]),
           dict(x=-2.7,y=0,z=.5,a=0,size=[.3,.3,.5])]
    return SiteScene(dict(schema='wendy.house-site.v1',floor_z=0,boxes=boxes,
                         preview=dict(bounds=[[-3,-2,0],[3,2,2.7]],meshes=[floor]+walls)))


class SamplingTests(unittest.TestCase):
    def test_wall_lenses_face_room_avoid_openings_and_respect_height(self):
        scene=room();samples,total=wall_samples(scene)
        self.assertGreater(total,1000)
        self.assertEqual(len(samples),RECIPE['max_wall_views'])
        self.assertEqual({s['height_m'] for s in samples},{1.2,1.6,2.,2.4})
        for s in samples:
            self.assertTrue(scene.camera_clear(s['xy'],s['height_m']))
            forward=np.array([np.cos(s['yaw']),np.sin(s['yaw'])])
            self.assertGreaterEqual(forward@np.array(s['inward']),.49)
            if s['wall_id']=='west-lintel':self.assertGreaterEqual(s['height_m'],2.2)
            t=sample_pose(s,scene)
            np.testing.assert_allclose(t[:3,3],[s['xy'][0],s['height_m'],-s['xy'][1]])
        self.assertFalse(scene.valid_pose([-2.88,1]))
        self.assertTrue(scene.camera_clear([-2.88,1],2.))
        self.assertFalse(scene.camera_clear([-2.7,0],.8))
        self.assertTrue(scene.camera_clear([-2.7,0],1.6))

    def test_sampling_is_bounded_deterministic_and_validation_poses_are_new(self):
        scene=room();recipe=dict(RECIPE,max_wall_views=128)
        a,total=wall_samples(scene,recipe);b,_=wall_samples(scene,recipe)
        self.assertEqual(a,b);self.assertEqual(len(a),128)
        self.assertEqual({s['wall_id'] for s in a},{s['wall_id'] for s in b})
        for sample in a:
            pose=validation_pose(sample,scene)
            if pose is not None:
                self.assertGreater(np.linalg.norm(pose[:3,3]-sample_pose(sample,scene)[:3,3]),.1)
                self.assertTrue(scene.camera_clear([pose[0,3],-pose[2,3]],pose[1,3]-scene.floor))

if __name__=='__main__':unittest.main()
