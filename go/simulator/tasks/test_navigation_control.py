import math
import unittest
from navigation_control import viewpoint_direction, translation_progress, waypoint_velocity


class NavigationControlTests(unittest.TestCase):
    def test_selects_observed_escape_without_lowering_clearance(self):
        self.assertEqual(viewpoint_direction(lambda a: 1. if a == math.pi else .3), math.pi)
        self.assertEqual(viewpoint_direction(lambda a: 1.), 0.)
        for gap in (0., .6, .84):
            with self.assertRaises(ValueError):
                viewpoint_direction(lambda a: gap)

    def test_sideways_drift_is_not_forward_progress(self):
        progress, cross = translation_progress([0,0,0], [0,.3,0], 0)
        self.assertEqual(progress, 0)
        self.assertAlmostEqual(cross, .3)
        progress, cross = translation_progress([0,0,math.pi/2], [0,-.25,math.pi/2], math.pi)
        self.assertAlmostEqual(progress, .25)
        self.assertAlmostEqual(cross, 0.)

    def test_waypoint_uses_body_coordinates_with_bounded_speed(self):
        self.assertEqual(waypoint_velocity(0, 2, 0), (0.,.3,0.))
        self.assertEqual(waypoint_velocity(2, 0, 0), (.3,0.,0.))
        self.assertEqual(waypoint_velocity(.1, 0, 0), (0.,0.,0.))
        vx,vy,wz = waypoint_velocity(2, 0, math.pi/2)
        self.assertAlmostEqual(vx,0.)
        self.assertAlmostEqual(vy,-.3)
        for angle in range(-180, 181):
            vx, vy, wz = waypoint_velocity(math.cos(math.radians(angle)),math.sin(math.radians(angle)),0)
            self.assertLessEqual(math.hypot(vx,vy), .3000000001)
            self.assertEqual(wz, 0.)

class ScanFrameTests(unittest.TestCase):
    def test_front_and_rear_clearance_apply_opposite_offset(self):
        from navigation_control import scan_clearance
        front = scan_clearance([.4]*5,-.02,.01,[.28,0],0)
        rear = scan_clearance([.8]*5,math.pi-.02,.01,[.28,0],math.pi)
        self.assertAlmostEqual(front,.68,places=3)
        self.assertAlmostEqual(rear,.52,places=3)

    def test_unknown_returns_do_not_become_free_floor(self):
        from navigation_control import scan_clearance
        self.assertEqual(scan_clearance([float('inf')]*100,-.4,.008,[.28,0],0),0.)
        self.assertEqual(scan_clearance([1.]*3+[float('nan')]*97,-.4,.008,[.28,0],0),0.)

class CornerTrackingTests(unittest.TestCase):
    def test_intermediate_grid_corner_cannot_be_skipped_from_next_cell(self):
        self.assertEqual(waypoint_velocity(.18,0,0), (0.,0.,0.))
        self.assertEqual(waypoint_velocity(.18,0,0,arrival_radius=.05), (.3,0.,0.))
        self.assertEqual(waypoint_velocity(.04,0,0,arrival_radius=.05), (0.,0.,0.))

class PathSmoothingTests(unittest.TestCase):
    def test_removes_detour_through_known_free_floor(self):
        from navigation_control import smooth_grid_path
        cells = {(x,y) for x in range(4) for y in range(4)}
        self.assertEqual(smooth_grid_path([(0,0),(1,0),(1,1),(2,1),(3,1)],cells), [(3,1)])

    def test_does_not_cut_a_blocked_diagonal_corner(self):
        from navigation_control import smooth_grid_path
        path=[(0,0),(1,0),(2,0),(2,1),(2,2)]
        cells=set(path)
        self.assertEqual(smooth_grid_path(path,cells), [(2,0),(2,2)])
