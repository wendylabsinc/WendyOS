import base64
import hashlib
import io
import json
import math
import os
import sys
import threading
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import numpy as np
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from navigation import MapGrid, NavigationRefused, Navigator
from site_route import SiteRouter, PlacementEpoch, preview_route, compose, navigation_snapshot, doorway_approach
from test_navigation import snapshot


def quad(a, b, category, **extra):
    (ax, ay), (bx, by) = a, b
    return {'category': category, 'vertices': [[ax, ay, 0], [bx, by, 0], [bx, by, 2.2], [ax, ay, 2.2]], 'triangles': [[0, 1, 2], [0, 2, 3]], **extra}


OUTER = [(0, 0), (9, 0), (9, 6), (0, 6)]
DIVIDER = [((5, 0), (5, 2)), ((5, 4), (5, 6))]          # a wall across the room with a 2 m doorway
DOOR = {'id': 'door-a', 'name': 'Door0', 'a': [5, 2], 'b': [5, 4], 'width_m': 2.}
TABLE = {'category': 'Table', 'vertices': [[1, 4.5, .7], [2, 4.5, .7], [2, 5.5, .7], [1, 5.5, .7]], 'triangles': [[0, 1, 2], [0, 2, 3]]}
IDLE = {'running': False, 'dry_run': True, 'state': 'idle', 'goal': None, 'path': []}


def site():
    walls = [quad(OUTER[i], OUTER[(i+1) % 4], 'Wall') for i in range(4)] + [quad(a, b, 'Wall') for a, b in DIVIDER]
    floor = {'category': 'Floor', 'vertices': [[0, 0, 0], [9, 0, 0], [9, 6, 0], [0, 6, 0]], 'triangles': [[0, 1, 2], [0, 2, 3]]}
    return {'schema': 'wendy.site-preview.v1', 'site_id': 'site', 'model_revision': 'rev', 'model_sha256': 'a'*64,
            'meshes': walls + [quad((5, 2), (5, 4), 'Door', id='door-a', name='Door0'), TABLE, floor]}


def cell(v):
    return math.floor((v + 16) / .1)


class Live:
    """The mapper's atomic snapshot: its own free/occupied grid, pose, health and explorer state. Go2 frame = scan frame here."""

    def __init__(self):
        self.grid = np.zeros((320, 320), dtype=np.uint8)
        self.free(0, 9, 0, 6)
        self.data = {**snapshot(), 'scan_id': 120, 'pose': {'x': 2., 'y': 3., 'yaw_rad': 0.}, 'explorer': dict(IDLE)}

    def free(self, x0, x1, y0, y1, value=1):
        self.grid[cell(x0):cell(x1), cell(y0):cell(y1)] = value

    def wall(self, a, b):
        for t in np.linspace(0, 1, 200):
            self.grid[cell(a[0]+t*(b[0]-a[0])), cell(a[1]+t*(b[1]-a[1]))] = 2

    def read(self):
        raw = self.grid.tobytes()
        self.data['grid'] = {**self.data['grid'], 'data': base64.b64encode(raw).decode(), 'sha256': hashlib.sha256(raw).hexdigest()}
        return self.data


class SiteRouteTests(unittest.TestCase):
    def setUp(self):
        self.router = SiteRouter(site())
        self.epochs = PlacementEpoch(self.router.identity)
        self.placement = {'state': 'placed', 'transform': {'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 'source': object(),
                          'map_age_s': 1., 'scans_published': 100, 'link_down': False, 'confidence': {'best': .3, 'runner_up': .2}}
        self.live = Live()
        self.doors = [{**DOOR, 'state': 'open'}]

    def preview(self, goal, **options):
        return preview_route(self.router, self.epochs, self.placement, self.live.read() if self.live else None, self.doors,
                             {'site_id': 'site', 'model_revision': 'rev', 'goal_xy_m': goal}, **options)

    def test_open_floor_route_is_read_only_and_starts_at_the_measured_pose(self):
        result = self.preview([3.5, 3.2])
        self.assertEqual(result['status'], 'route', result['reason'])
        self.assertEqual(result['path_m'][0], [2., 3.])
        self.assertLess(math.dist(result['path_m'][-1], [3.5, 3.2]), .1)
        self.assertTrue(result['read_only']); self.assertFalse(result['motion_enabled'])
        self.assertFalse(result['pose_basis']['surveyed'])
        self.assertEqual(result['motion_blockers'], ['click_navigation_not_enabled'])
        self.assertEqual(self.preview([3.5, 3.2], motion_enabled=True)['motion_blockers'], [])
        self.assertAlmostEqual(result['pose_age_s'], .1)

    def test_open_floor_preview_does_not_take_a_doorway_blocker_from_flank_ranges(self):
        self.router = SiteRouter(site(), allow_unseen_global=True)
        self.live.data['explorer'].update(min_left_dist_m=.18, min_right_dist_m=2.01)
        result = self.preview([3.5, 3.2], motion_enabled=True)
        self.assertEqual(result['status'], 'route')
        self.assertEqual(result['motion_blockers'], [])

    def test_goal_off_floor_in_furniture_and_too_close_to_a_wall(self):
        self.assertEqual(self.preview([12., 3.])['reason'], 'goal_off_floor')
        self.assertEqual(self.preview([1.5, 5.])['reason'], 'goal_in_wall_or_furniture')
        self.assertEqual(self.preview([.45, 3.])['reason'], 'goal_too_close_to_obstacle')
        for result in (self.preview([12., 3.]), self.preview([.45, 3.])):
            self.assertEqual(result['status'], 'refused'); self.assertEqual(result['path_m'], [])

    def test_live_obstacles_block_and_floor_the_mapper_never_cleared_stays_unknown(self):
        self.live.wall((3.5, 2.5), (3.5, 3.5))
        self.assertEqual(self.preview([3.5, 3.])['reason'], 'goal_on_lidar_obstacle')
        # The scan says floor; the mapper's LiDAR never cleared it. Unknown stays unknown.
        self.setUp(); self.live.free(3, 9, 0, 6, value=0)
        self.assertEqual(self.preview([4.3, 3.])['reason'], 'goal_not_seen_by_lidar')
        self.assertEqual(self.preview([2.3, 3.4])['status'], 'route')
        self.assertEqual(self.preview([2.7, 3.])['reason'], 'goal_too_close_to_obstacle')      # unknown keeps the same clearance

    def test_the_scan_blocks_where_the_live_grid_alone_would_not(self):
        # LiDAR sees under a table and calls it free; the scan's table still blocks.
        self.assertTrue(self.live.grid[cell(1.5), cell(5.)] == 1)
        self.assertEqual(self.preview([1.5, 5.])['reason'], 'goal_in_wall_or_furniture')

    def test_route_goes_around_a_live_obstacle_with_the_planner_clearance(self):
        self.live.wall((3., 2.6), (3., 3.4))
        result = self.preview([4.5, 3.])
        self.assertEqual(result['status'], 'route', result['reason'])
        self.assertTrue(all(math.dist(p, [3., y]) >= .55 for p in result['path_m'] for y in np.arange(2.6, 3.41, .1)))
        self.assertGreater(result['length_m'], 2.9)

    def test_route_passes_through_an_open_doorway_and_never_through_the_wall(self):
        result = self.preview([7., 3.])
        self.assertEqual(result['status'], 'route', result['reason'])
        crossing = [p for p in result['path_m'] if 4.8 <= p[0] <= 5.2]
        self.assertTrue(crossing); self.assertTrue(all(2.5 < p[1] < 3.5 for p in crossing))

    def test_unknown_door_blocks_and_is_named(self):
        self.doors = [{**DOOR, 'state': 'unknown'}]
        result = self.preview([7., 3.])
        self.assertEqual(result['status'], 'refused')
        self.assertEqual(result['reason'], 'route_needs_door_not_known_open')
        self.assertEqual([{k: d[k] for k in ('id', 'name', 'state', 'blocked_because')} for d in result['blocking_doors']],
                         [{'id': 'door-a', 'name': 'Door0', 'state': 'unknown', 'blocked_because': 'door_not_known_open'}])

    def test_closed_door_blocks(self):
        self.doors = [{**DOOR, 'state': 'closed'}]; self.live.wall((5, 2), (5, 4))
        result = self.preview([7., 3.])
        self.assertEqual(result['status'], 'refused'); self.assertEqual(result['path_m'], [])
        # A scan door nobody reported on also stays shut.
        self.setUp(); self.doors = []
        self.assertEqual(self.preview([7., 3.])['status'], 'refused')

    def test_unsure_stale_restarted_frozen_or_unhealthy_inputs_refuse(self):
        cases = {'go2_not_placed': lambda: self.placement.update(state='unsure', transform=None),
                 'go2_map_stale': lambda: self.placement.update(link_down=True),
                 'go2_placement_not_checked': lambda: self.placement.update(confidence=None),
                 'go2_pose_stale': lambda: self.live.data.update(age_s=.6),
                 'go2_mapper_restarted': lambda: self.live.data.update(scan_id=3),
                 'go2_pose_unavailable': lambda: setattr(self, 'live', None),
                 'go2_slam_unhealthy': lambda: self.live.data.update(slam_health={'confidence': .2, 'consecutive_rejects': 0}),
                 # The mapper's frozen pose: fresh age, full confidence, but scans are being rejected.
                 'go2_slam_unhealthy()': lambda: self.live.data.update(slam_health={'confidence': 1., 'consecutive_rejects': 4, 'mismatch_reason': 'icp_jump:0.41m'}),
                 '(go2_slam_unhealthy)': lambda: self.live.data.update(slam_health={'confidence': 1., 'consecutive_rejects': 0, 'mismatch_reason': 'icp_jump:0.41m'})}
        for reason, change in cases.items():
            self.setUp(); change()
            with self.subTest(reason=reason):
                result = self.preview([3.5, 3.2])
                self.assertEqual(result['status'], 'refused'); self.assertRegex(result['reason'], reason)
                self.assertEqual(result['path_m'], [])

    def test_tampered_grid_is_refused(self):
        data = self.live.read(); data['grid']['sha256'] = '0'*64
        result = preview_route(self.router, self.epochs, self.placement, data, self.doors, {'site_id': 'site', 'model_revision': 'rev', 'goal_xy_m': [3.5, 3.2]})
        self.assertEqual(result['reason'], 'go2_pose_unavailable')

    def test_go2_boxed_in_has_no_start(self):
        self.live.wall((1.7, 2.6), (2.3, 2.6)); self.live.wall((1.7, 3.4), (2.3, 3.4))
        self.assertEqual(self.preview([3.5, 3.2])['reason'], 'go2_too_close_to_obstacle_or_unseen_floor')

    def test_a_busy_explorer_shows_the_route_but_blocks_driving(self):
        self.live.data['explorer']['running'] = True
        result = self.preview([3.5, 3.2], motion_enabled=True)
        self.assertEqual(result['status'], 'route'); self.assertEqual(result['motion_blockers'], ['go2_explorer_not_idle'])
        with self.assertRaisesRegex(NavigationRefused, 'go2_explorer_not_idle'):
            navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), self.doors))

    def test_goal_for_another_scan_or_malformed_goal_is_rejected(self):
        for bad in ({'site_id': 'other'}, {'goal_xy_m': [1, float('nan')]}, {'goal_xy_m': [1, 2, 3]}, {'goal_xy_m': [True, 2]}):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                preview_route(self.router, self.epochs, self.placement, self.live.read(), self.doors,
                              {'site_id': 'site', 'model_revision': 'rev', 'goal_xy_m': [3, 3], **bad})

    def test_placement_turns_and_shifts_the_live_grid_onto_the_scan(self):
        # Go2's frame sits at scan (2, 3) turned 90 degrees: its +x is the scan's +y.
        self.placement['transform'] = {'yaw_rad': math.pi/2, 'translation_xy_m': [2., 3.]}
        self.live.grid[:] = 0; self.live.free(-3, 3, -7, 2)          # scan x 0..9, y 0..6 in Go2's frame
        self.live.data['pose'] = {'x': 0., 'y': 0., 'yaw_rad': 0.}
        self.live.wall((.5, -1.5), (-.5, -1.5))                       # scan (3.5, 2.5)-(3.5, 3.5)
        result = self.preview([2.3, 3.4])
        self.assertEqual(result['status'], 'route', result['reason'])
        self.assertAlmostEqual(result['pose']['x'], 2.); self.assertAlmostEqual(result['pose']['y'], 3.)
        self.assertAlmostEqual(result['pose']['yaw_rad'], math.pi/2)
        self.assertEqual(self.preview([3.5, 3.])['reason'], 'goal_on_lidar_obstacle')

    def test_placement_error_margin_grows_scan_obstacles_only(self):
        self.live.wall((3., 2.6), (3., 3.4)); wide = SiteRouter(site(), pose_margin_m=.3)
        args = (self.doors, self.live.grid, self.placement['transform'])
        self.assertGreater(wide.layers(*args)['scan_blocked'].sum(), self.router.layers(*args)['scan_blocked'].sum())
        self.assertEqual(wide.layers(*args)['lidar'].sum(), self.router.layers(*args)['lidar'].sum())
        with self.assertRaises(ValueError): SiteRouter(site(), clearance=.4)

    def test_epoch_binds_placement_and_mapper_map_and_changes_with_either(self):
        epochs = PlacementEpoch(self.router.identity)
        first = epochs.current({'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 10, 'map-a')
        self.assertEqual(first, epochs.current({'yaw_rad': .005, 'translation_xy_m': [.02, 0.]}, 11, 'map-a'))
        moved = epochs.current({'yaw_rad': 0., 'translation_xy_m': [.5, 0.]}, 12, 'map-a')
        self.assertNotEqual(first, moved)
        self.assertNotEqual(moved, epochs.current({'yaw_rad': 0., 'translation_xy_m': [.5, 0.]}, 2, 'map-b'))
        epochs.void()
        self.assertNotIn(epochs.current({'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 3, 'map-b'), (first, moved))
        one = self.preview([3.5, 3.2])['map_epoch']
        self.assertEqual(one, self.preview([3.5, 3.2])['map_epoch'])
        self.live.data['map_epoch'] = '33333333-3333-4333-8333-333333333333'
        self.assertNotEqual(one, self.preview([3.5, 3.2])['map_epoch'])

    def test_motion_planner_still_requires_a_reported_idle_explorer(self):
        data = snapshot(); data['explorer'] = None
        with self.assertRaisesRegex(NavigationRefused, 'competing_mapper_owner'): MapGrid(data)
        self.assertTrue(MapGrid(data, require_idle_owner=False).free((160, 160)))






class CrossRoomRouteTests(unittest.TestCase):
    """Two-layer global/local cross-room routing: plans across unseen Room 3 floor & narrow open doors,
    while strictly gating every physical step on live LiDAR seen & clear cells."""

    def narrow_site(self):
        # 1.0 m doorway (y in [2.5, 3.5]) between room A (x<5) and room B (x>5) — narrower than 2*(0.55+0.15)=1.40 m!
        walls = [quad(OUTER[i], OUTER[(i+1) % 4], 'Wall') for i in range(4)] + [quad((5, 0), (5, 2.5), 'Wall'), quad((5, 3.5), (5, 6), 'Wall')]
        floor = {'category': 'Floor', 'vertices': [[0, 0, 0], [9, 0, 0], [9, 6, 0], [0, 6, 0]], 'triangles': [[0, 1, 2], [0, 2, 3]]}
        return {'schema': 'wendy.site-preview.v1', 'site_id': 'site', 'model_revision': 'rev', 'model_sha256': 'a'*64,
                'meshes': walls + [quad((5, 2.5), (5, 3.5), 'Door', id='door-narrow', name='DoorNarrow'), floor]}

    def make_env(self):
        router = SiteRouter(self.narrow_site(), allow_unseen_global=True)
        epochs = PlacementEpoch(router.identity)
        placement = {'state': 'placed', 'transform': {'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 'source': object(),
                     'map_age_s': 1., 'scans_published': 100, 'link_down': False, 'confidence': {'best': .3, 'runner_up': .2}}
        live = Live()
        live.grid[:] = 0
        live.free(0, 4.9, 0, 6)  # Go2 has ONLY scanned room A; room B (x >= 4.9) is completely unseen!
        door = {'id': 'door-narrow', 'name': 'DoorNarrow', 'a': [5, 2.5], 'b': [5, 3.5], 'width_m': 1.0, 'state': 'unknown'}
        return router, epochs, placement, live, door

    def test_unknown_door_blocks_even_in_global_mode_and_open_door_can_preview_unseen_room(self):
        router, epochs, placement, live, door = self.make_env()
        preview = preview_route(router, epochs, placement, live.read(), [door],
                                {'site_id': 'site', 'model_revision': 'rev', 'goal_xy_m': [7.0, 3.0]}, motion_enabled=True, max_route_m=10.)
        self.assertEqual(preview['status'], 'refused', preview)
        self.assertEqual(preview['reason'], 'route_needs_door_not_known_open')
        door['state'] = 'open'
        preview = preview_route(router, epochs, placement, live.read(), [door],
                                {'site_id': 'site', 'model_revision': 'rev', 'goal_xy_m': [7.0, 3.0]}, motion_enabled=True, max_route_m=10.)
        self.assertEqual(preview['status'], 'route', preview)
        self.assertGreater(preview['length_m'], 4.5)
        self.assertLess(math.dist(preview['path_m'][-1], [7.0, 3.0]), .15)
        # Confirmed CLOSED door must still block the cross-room route!
        closed = {**door, 'state': 'closed'}
        refused = preview_route(router, epochs, placement, live.read(), [closed],
                                {'site_id': 'site', 'model_revision': 'rev', 'goal_xy_m': [7.0, 3.0]}, motion_enabled=True, max_route_m=10.)
        self.assertEqual(refused['status'], 'refused')

    def test_physical_step_refuses_to_enter_unseen_floor_until_lidar_sees_it(self):
        router, epochs, placement, live, door = self.make_env()
        door['state'] = 'open'
        nav = Navigator(lambda: navigation_snapshot(router, compose(router, epochs, placement, live.read(), [door])), {})
        plan = nav.point_plan([7.0, 3.0], nav.map(), max_route_m=10.)
        # At x=2.0 (plenty of seen floor ahead), Go2 steps forward toward the doorway.
        step1 = nav.progress(plan['plan_id'])
        self.assertEqual(step1['offered_action'], {'action': 'forward', 'amount': 1.})    # 2.9 m of seen, clear floor ahead
        # Right near the edge of unseen floor (x=4.45 facing +X where x>=4.9 is unseen): MUST NEVER step forward into unseen floor!
        live.data['pose'] = {'x': 4.45, 'y': 3.0, 'yaw_rad': 0.}
        try:
            edge_step = nav.progress(plan['plan_id'])
            self.assertNotEqual(edge_step['offered_action']['action'], 'forward')
        except NavigationRefused as problem:
            self.assertIn(str(problem), ('swept_forward_corridor_not_clear', 'start_clearance_not_mapped', 'doorway_not_measured_yet'))
        # Once LiDAR sees through the 1.0 m open doorway into room B, Go2 steps cleanly through!
        live.data['pose'] = {'x': 4.65, 'y': 3.0, 'yaw_rad': 0.}
        live.free(4.8, 7.5, 2.0, 4.0)
        step_through = nav.progress(plan['plan_id'])
        self.assertEqual(step_through['offered_action'], {'action': 'forward_doorway', 'amount': .5, 'door': 'DoorNarrow'})


if __name__ == '__main__':
    unittest.main()


class DoorwayTests(unittest.TestCase):
    """Two rooms (x < 5 and x > 5) joined by the scan's 2 m doorway at x = 5, y 2..4. Go2 stands in the left one."""
    REQUEST = {'site_id': 'site', 'model_revision': 'rev'}

    def setUp(self):
        self.router = SiteRouter(site(), allow_unseen_global=True)
        self.epochs = PlacementEpoch(self.router.identity)
        self.placement = {'state': 'placed', 'transform': {'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 'source': object(),
                          'map_age_s': 1., 'scans_published': 100, 'link_down': False, 'confidence': {'best': .3, 'runner_up': .2}}
        self.live = Live()
        self.door = {**DOOR, 'state': 'open'}

    def jambs(self, low, high):
        """What LiDAR sees of the dividing wall: solid except between y = low and y = high."""
        self.live.wall((5.05, 0), (5.05, low))
        self.live.wall((5.05, high), (5.05, 5.99))

    def preview(self, goal, **options):
        return preview_route(self.router, self.epochs, self.placement, self.live.read(), [self.door],
                             {**self.REQUEST, 'goal_xy_m': goal}, motion_enabled=True, max_route_m=10., **options)

    def test_route_through_an_open_door_lidar_sees_as_wide_enough(self):
        self.jambs(2.2, 3.8)
        result = self.preview([7.5, 3.])
        self.assertEqual(result['status'], 'route', result)
        door = result['doors'][0]
        self.assertTrue(door['passable'])
        self.assertGreaterEqual(door['free_width_m'], 1.4)
        crossing = [p for p in result['path_m'] if 4.9 < p[0] < 5.2]
        self.assertTrue(crossing and all(2.6 < p[1] < 3.4 for p in crossing), crossing)

    def test_closed_door_is_refused_and_named(self):
        self.door['state'] = 'closed'
        result = self.preview([7.5, 3.])
        self.assertEqual((result['status'], result['reason']), ('refused', 'route_needs_door_not_known_open'))
        self.assertEqual(result['blocking_doors'][0]['blocked_because'], 'door_closed')
        self.assertEqual(result['path_m'], [])

    def test_door_narrower_than_go2_can_pass_is_refused_with_the_measured_width(self):
        # A 0.5 m opening: less than Go2's body plus the controller's flank check on both sides.
        self.jambs(2.75, 3.25)
        far = self.preview([7.5, 3.])                       # from 3 m away it is not judged yet: Go2 may walk up and look
        self.assertEqual(far['status'], 'route', far)
        self.assertTrue(far['doors'][0]['provisional'])
        self.live.data['pose'] = {'x': 4.0, 'y': 3., 'yaw_rad': 0.}
        result = self.preview([7.5, 3.])
        self.assertEqual((result['status'], result['reason']), ('refused', 'doorway_too_narrow'), result)
        door = result['blocking_doors'][0]
        self.assertEqual(door['name'], 'Door0')
        self.assertTrue(.3 <= door['free_width_m'] <= .55, door)   # narrowest of five lines, 5 cm steps
        self.assertEqual(door['required_width_m'], .7)
        self.assertFalse(next(d for d in result['doors'] if d['name'] == 'Door0')['passable'])

    def test_object_past_a_door_go2_cannot_use_becomes_a_route_to_the_door_marked_partial(self):
        self.jambs(2.75, 3.25)
        self.live.data['pose'] = {'x': 4.0, 'y': 3., 'yaw_rad': 0.}
        refused = self.preview([7.5, 3.])
        partial = doorway_approach(self.router, self.epochs, self.placement, self.live.read(), [self.door], self.REQUEST, refused, [7.5, 3.],
                                   motion_enabled=True, max_route_m=10.)
        self.assertEqual(partial['status'], 'route')
        self.assertLess(partial['goal_xy_m'][0], 4.3)                 # on Go2's side, clear of the door
        self.assertEqual(partial['partial']['reason'], 'doorway_too_narrow')
        self.assertEqual(partial['partial']['door']['name'], 'Door0')
        self.assertAlmostEqual(partial['partial']['distance_to_object_m'], math.dist(partial['goal_xy_m'], [7.5, 3.]), places=2)
        # A route that simply has no way through is not turned into a doorway approach.
        self.assertIsNone(doorway_approach(self.router, self.epochs, self.placement, self.live.read(), [self.door], self.REQUEST,
                                           {**refused, 'reason': 'no_known_free_route'}, [7.5, 3.]))

    def walk(self, goal, start, limit=40):
        """Run a plan on a perfect robot: every offered action is carried out exactly. Returns the actions and final pose."""
        self.live.data['pose'] = dict(start)
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan(goal, nav.map(), max_route_m=10.)
        actions = []
        for _ in range(limit):
            step = nav.progress(plan['plan_id'])
            if step.get('arrived'):
                break
            action = step['offered_action']
            actions.append(action)
            pose = self.live.data['pose']
            name, amount = action['action'], action['amount']
            if name in ('rotate_left', 'align_left'): pose['yaw_rad'] += math.radians(amount)
            elif name in ('rotate_right', 'align_right'): pose['yaw_rad'] -= math.radians(amount)
            else:
                angle = pose['yaw_rad'] + {'forward': 0, 'forward_doorway': 0, 'backward': math.pi, 'left': math.pi/2, 'nudge_left': math.pi/2,
                                           'right': -math.pi/2, 'nudge_right': -math.pi/2}[name]
                pose['x'] += amount*math.cos(angle); pose['y'] += amount*math.sin(angle)
        return actions, self.live.data['pose']

    def test_an_080_m_doorway_is_a_route_and_go2_lines_up_then_walks_straight_through(self):
        self.jambs(2.5, 3.5)        # 0.8 m of free cells between the jambs
        result = self.preview([7.5, 3.])
        self.assertEqual(result['status'], 'route', result)
        self.assertTrue(result['doors'][0]['passable'])
        actions, pose = self.walk([7.5, 3.], {'x': 2., 'y': 2.2, 'yaw_rad': 0.})
        self.assertLess(math.dist([pose['x'], pose['y']], [7.5, 3.]), .4, actions)
        names = [a['action'] for a in actions]
        first = names.index('forward_doorway')
        through = [a for a in actions if a['action'] == 'forward_doorway']
        self.assertGreaterEqual(sum(a['amount'] for a in through), 1.2)        # from the line-up point to clear of the far jambs
        self.assertTrue(all(a['door'] == 'Door0' for a in through))
        # Once the straight walk starts nothing else is offered until Go2 is out the other side.
        last = len(names) - 1 - names[::-1].index('forward_doorway')
        self.assertEqual(set(names[first:last+1]), {'forward_doorway'}, names)

    def test_go2_beside_the_axis_is_squared_up_and_moved_onto_it_before_the_door(self):
        self.jambs(2.5, 3.5)        # 0.8 m of free cells between the jambs
        self.live.data['pose'] = {'x': 4.1, 'y': 3.3, 'yaw_rad': 0.}       # 0.9 m before the door, 0.3 m left of its axis
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([7.5, 3.], nav.map(), max_route_m=10.)
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'nudge_right', 'amount': .25, 'door': 'Door0'})
        self.live.data['pose'] = {'x': 4.1, 'y': 3.05, 'yaw_rad': math.radians(12)}   # nearly on it, pointing at the left jamb
        step = nav.progress(plan['plan_id'])['offered_action']
        self.assertEqual(step['action'], 'align_right')
        # Alignment turns are whole degrees since 00424096 (they were multiples of 5).
        self.assertTrue(10 <= step['amount'] <= 15, step)

    def test_go2_standing_in_the_doorway_only_ever_goes_straight_on(self):
        self.jambs(2.5, 3.5)        # 0.8 m of free cells between the jambs
        self.live.data['pose'] = {'x': 5.1, 'y': 3., 'yaw_rad': math.radians(14)}    # on the door line, askew: square up first
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([7.5, 3.], nav.map(), max_route_m=10.)
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'align_right', 'amount': 14, 'door': 'Door0'})
        self.live.data['pose'] = {'x': 5.2, 'y': 3., 'yaw_rad': math.radians(6)}     # just past the door line, between the jambs
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([7.5, 3.], nav.map(), max_route_m=10.)
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'forward_doorway', 'amount': .5, 'door': 'Door0'})
        # Something LiDAR has mapped in the way ahead: it is never walked into (Go2 may turn to a clearer line, or stop).
        self.live.wall((5.6, 2.8), (5.6, 3.3))
        try:
            self.assertNotEqual(nav.progress(plan['plan_id'])['offered_action']['action'], 'forward_doorway')
        except NavigationRefused as problem:
            self.assertIn(str(problem), ('doorway_lane_not_clear', 'no_known_free_route', 'start_clearance_not_mapped'))

    def test_something_just_inside_the_door_moves_the_line_through_it_or_closes_the_door(self):
        self.jambs(2.5, 3.5)
        result = self.preview([7.5, 3.])
        self.assertGreaterEqual(result['doors'][0]['lane_clearance_m'], .3)
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        square = nav.map().door_crossings[0]
        self.assertEqual([abs(v) for v in square['normal']], [1., 0.])
        self.assertLess(math.dist(square['centre'], [5., 3.]), .06)
        # A door leaf standing half open into the far room, hinged on the upper jamb: the straight line is no longer the roomiest.
        self.live.wall((5.1, 3.45), (5.9, 3.2))
        askew = nav.map().door_crossings[0]
        self.assertNotEqual((askew['centre'], askew['normal']), (square['centre'], square['normal']))
        heading = [v * (1 if askew['normal'][0] > 0 else -1) for v in askew['normal']]
        self.assertLess(heading[1], 0)                                  # into the far room it leans away from the leaf
        self.assertEqual(self.preview([7.5, 3.])['status'], 'route')
        # Blocked right across: no line through it has room, so the door is refused and named.
        self.live.data['pose'] = {'x': 4.0, 'y': 3., 'yaw_rad': 0.}       # judged from the line-up point, not from across the room
        self.live.wall((5.5, 2.4), (5.5, 3.6))
        blocked = self.preview([7.5, 3.])
        self.assertEqual((blocked['status'], blocked['reason']), ('refused', 'doorway_obstructed'), blocked)
        self.assertEqual(blocked['blocking_doors'][0]['name'], 'Door0')
        self.assertLess(blocked['blocking_doors'][0]['lane_clearance_m'], .25)

    def test_oblique_obstructed_opening_is_rechecked_from_the_lineup_point(self):
        self.jambs(2.5, 3.5)
        # The throat is wide enough, but cells beyond it block every straight crossing lane.
        self.live.wall((5.75, 2.8), (5.75, 3.2))
        self.live.data['pose'] = {'x': 4.1, 'y': 3.55, 'yaw_rad': 0.}
        goal = [7.5, 3.]
        result = self.preview(goal)
        self.assertEqual(result['status'], 'route', result)
        self.assertTrue(result['doors'][0]['provisional'], result)
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan(goal, nav.map(), max_route_m=10.)
        approach = nav.progress(plan['plan_id'])
        self.assertNotEqual(approach['offered_action']['action'], 'forward_doorway')
        self.assertTrue(approach['path_m'] and all(p[0] < 5. for p in approach['path_m']), approach)

        self.live.data['pose'] = {'x': 4.1, 'y': 3., 'yaw_rad': 0.}
        blocked = self.preview(goal)
        self.assertEqual(blocked['reason'], 'doorway_obstructed', blocked)
        with self.assertRaises(NavigationRefused):
            nav.progress(plan['plan_id'])

        self.live.free(5.7, 5.9, 2.7, 3.3)
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action']['action'], 'forward_doorway')

    def test_a_door_not_measured_from_close_up_is_walked_up_to_and_faced_before_anything_goes_through(self):
        self.jambs(2.5, 3.5)
        self.live.free(4.6, 5.6, 2., 4., value=0)            # the doorway itself has not been seen yet
        self.jambs(2.5, 3.5)
        self.live.data['pose'] = {'x': 2., 'y': 2.2, 'yaw_rad': 0.}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([7.5, 3.], nav.map(), max_route_m=10.)
        self.assertTrue(nav.map().door_crossings[0]['provisional'])
        self.assertNotIn(nav.progress(plan['plan_id'])['offered_action']['action'], ('forward_doorway',))
        # At the line-up point, turned away: it turns to face the door, and then stops until LiDAR has measured it.
        self.live.data['pose'] = {'x': 4.1, 'y': 3., 'yaw_rad': math.radians(40)}
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action']['action'], 'rotate_right')
        self.live.data['pose'] = {'x': 4.1, 'y': 3., 'yaw_rad': 0.}
        with self.assertRaisesRegex(NavigationRefused, 'doorway_not_measured_yet'):
            nav.progress(plan['plan_id'])
        # Now it has seen through: the same plan goes on as a measured crossing.
        self.live.free(4.6, 5.6, 2.6, 3.5)
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'forward_doorway', 'amount': .5, 'door': 'Door0'})

    def test_go2_standing_in_an_opening_that_now_reads_short_is_not_stranded(self):
        self.jambs(2.6, 3.4)                                  # reads 0.55 m: refused from in front of the door
        self.live.data['pose'] = {'x': 4.0, 'y': 3., 'yaw_rad': 0.}
        self.assertEqual(self.preview([7.5, 3.])['reason'], 'doorway_too_narrow')
        self.live.data['pose'] = {'x': 5.0, 'y': 3., 'yaw_rad': 0.}     # but Go2 is standing in it
        result = self.preview([7.5, 3.])
        self.assertEqual(result['status'], 'route', result)
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([7.5, 3.], nav.map(), max_route_m=10.)
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action']['action'], 'forward_doorway')

    def test_a_leaf_edge_in_the_strip_ahead_shifts_go2_to_the_roomier_side_instead_of_a_refused_step(self):
        self.jambs(2.5, 3.5)
        self.live.data['pose'] = {'x': 5.2, 'y': 3., 'yaw_rad': 0.}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([7.5, 3.], nav.map(), max_route_m=10.)
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': .56, 'min_left_dist_m': .27, 'min_right_dist_m': .43}     # as read in Door2
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'nudge_right', 'amount': .1, 'door': 'Door0'})
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': .56, 'min_left_dist_m': .27, 'min_right_dist_m': .3}
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'align_right', 'amount': 10, 'door': 'Door0'})
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': None, 'min_left_dist_m': .3, 'min_right_dist_m': .4}
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action']['action'], 'forward_doorway')

    def test_go2_recenters_before_a_turn_while_both_flanks_are_still_clear(self):
        self.live.data['pose'] = {'x': 2., 'y': 3., 'yaw_rad': math.pi}        # facing away from the goal: a turn is due
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([3.5, 3.], nav.map(), max_route_m=10.)
        self.assertIn(nav.progress(plan['plan_id'])['offered_action']['action'], ('rotate_left', 'rotate_right'))
        self.live.data['explorer'] = {**IDLE, 'min_left_dist_m': .24, 'min_right_dist_m': .74}
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'right', 'amount': .25})

    def test_doorway_flank_blocks_go_before_offering_an_impossible_turn_or_nudge(self):
        self.jambs(2.5, 3.5)
        self.live.data['pose'] = {'x': 5.1, 'y': 3., 'yaw_rad': math.radians(20)}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        goal = [7.5, 3.]
        plan = nav.point_plan(goal, nav.map(), max_route_m=10.)
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action']['action'], 'align_right')
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': .44, 'min_left_dist_m': .18, 'min_right_dist_m': .74}
        preview = self.preview(goal)
        self.assertEqual(preview['status'], 'route')
        self.assertIn('doorway_flank_too_close', preview['motion_blockers'])
        with self.assertRaisesRegex(NavigationRefused, 'doorway_flank_too_close'):
            nav.progress(plan['plan_id'])

    def test_go2_backs_away_from_an_obstacle_ahead_once_then_replans_from_its_new_pose(self):
        self.jambs(2.5, 3.5)
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': .42, 'min_left_dist_m': .37,
                                      'min_right_dist_m': .49, 'min_rear_dist_m': 1.49}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        plan = nav.point_plan([7.5, 3.], nav.map(), max_route_m=10.)
        for _ in range(2):
            self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'backward', 'amount': .25})
        self.live.data['pose']['x'] -= .25
        self.live.data['explorer']['min_corridor_front_m'] = 1.2
        next_step = nav.progress(plan['plan_id'])
        self.assertNotEqual(next_step['offered_action']['action'], 'backward')
        self.assertAlmostEqual(next_step['path_m'][0][0], self.live.data['pose']['x'])

    def test_go2_cannot_back_up_when_rear_or_flank_clearance_is_insufficient(self):
        self.jambs(2.5, 3.5)
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement, self.live.read(), [self.door])), {})
        for rear, left in ((.38, .37), (None, .37), (1.49, .18)):
            self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': .42, 'min_left_dist_m': left,
                                          'min_right_dist_m': .49, 'min_rear_dist_m': rear}
            grid = nav.map()
            self.assertFalse(nav.can_back_away(grid, {}, [grid.pose['x'], grid.pose['y']]))

    def test_short_goals_to_the_side_or_rear_can_be_reached_without_a_large_turn(self):
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': .79, 'min_left_dist_m': .6,
                                      'min_right_dist_m': 1.4, 'min_rear_dist_m': 2.63}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement,
                        self.live.read(), [self.door])), {}, turn_and_go=True)
        for goal, action in (([.9, 3.], 'backward'), ([2., 2.1], 'right')):
            with self.subTest(goal=goal):
                plan = nav.point_plan(goal, nav.map())
                self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': action, 'amount': .25})

    def test_short_run_never_offers_an_aligned_forward_step_below_the_controller_limit(self):
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': .79, 'min_left_dist_m': .6,
                                      'min_right_dist_m': 1.4, 'min_rear_dist_m': 2.63}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement,
                        self.live.read(), [self.door])), {}, turn_and_go=True)
        plan = nav.point_plan([3., 3.], nav.map())
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'right', 'amount': .25})
        self.live.data['explorer']['min_right_dist_m'] = .6
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'backward', 'amount': .25})
        self.live.data['explorer']['min_rear_dist_m'] = .38
        with self.assertRaisesRegex(NavigationRefused, 'swept_forward_corridor_not_clear'):
            nav.progress(plan['plan_id'])

    def test_turns_in_either_direction_then_checks_the_measured_corridor_before_walking(self):
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': 2., 'min_left_dist_m': .6,
                                      'min_right_dist_m': 1.4, 'min_rear_dist_m': 2.85}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement,
                        self.live.read(), [self.door])), {}, turn_and_go=True, max_forward_m=2.5)
        for yaw, action in ((-47, 'rotate_left'), (47, 'rotate_right')):
            self.live.data['pose']['yaw_rad'] = math.radians(yaw)
            plan = nav.point_plan([3.8, 3.], nav.map())
            turn = nav.progress(plan['plan_id'])['offered_action']
            self.assertEqual(turn['action'], action)
            self.assertAlmostEqual(turn['amount'], 47, delta=3)
        self.live.data['pose']['yaw_rad'] = 0.
        self.live.data['explorer']['min_corridor_front_m'] = .76
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'right', 'amount': .25})

    def test_forward_leg_preserves_the_controller_clearance_along_its_length(self):
        self.live.data['explorer'] = {**IDLE, 'min_corridor_front_m': 1.2, 'min_left_dist_m': 1.5,
                                      'min_right_dist_m': 1.5, 'min_rear_dist_m': 2.85}
        nav = Navigator(lambda: navigation_snapshot(self.router, compose(self.router, self.epochs, self.placement,
                        self.live.read(), [self.door])), {}, turn_and_go=True, max_forward_m=2.5)
        plan = nav.point_plan([3.8, 3.], nav.map())
        self.assertEqual(nav.progress(plan['plan_id'])['offered_action'], {'action': 'forward', 'amount': .25})

    def test_provisional_route_over_floor_lidar_has_not_seen_is_refused_once_lidar_shows_it_blocked(self):
        self.live.grid[:] = 0
        self.live.free(0, 4.9, 0, 6)                                # only Go2's own room has been seen
        self.door['state'] = 'open'
        result = self.preview([7.5, 3.])
        self.assertEqual(result['status'], 'route', result)
        self.assertIsNone(result['doors'][0]['free_width_m'])       # not measured yet: provisional
        # Go2 gets closer and its LiDAR finds the doorway filled.
        self.live.free(4.9, 5.4, 0, 6)
        self.live.wall((5.05, 0), (5.05, 5.99))
        blocked = self.preview([7.5, 3.])
        self.assertEqual(blocked['status'], 'refused')
        self.assertEqual(blocked['reason'], 'doorway_too_narrow')
        self.assertLess(blocked['blocking_doors'][0]['free_width_m'], .2)

    def test_a_route_longer_than_one_go_says_how_many_stages_it_needs(self):
        self.jambs(2.2, 3.8)
        self.live.data['pose'] = {'x': 1.5, 'y': 3., 'yaw_rad': 0.}
        # In quarter-metre steps this 6.5 m route is three Go presses of 12 legs.
        slow = self.preview([8., 3.], legs_per_go=12, max_forward_m=.25)
        self.assertEqual(slow['status'], 'route', slow)
        self.assertGreaterEqual(slow['estimated_legs'], math.ceil(slow['length_m'] / .25))
        self.assertEqual(slow['stages'], math.ceil(slow['estimated_legs'] / 12))
        self.assertGreaterEqual(slow['stages'], 3)
        # With steps of up to a metre it is far fewer legs, and the preview says which step size it assumed.
        result = self.preview([8., 3.], legs_per_go=12)
        self.assertEqual(result['max_forward_step_m'], 1.)
        self.assertLess(result['estimated_legs'], slow['estimated_legs'] / 2)
        self.assertGreaterEqual(result['estimated_legs'], math.ceil(result['length_m']))
        self.assertEqual(result['stages'], math.ceil(result['estimated_legs'] / 12))
        self.assertEqual(self.preview([2.5, 3.], legs_per_go=12)['stages'], 1)

    def test_turned_placement_never_loses_a_lidar_obstacle_and_does_not_fatten_it_by_a_cell(self):
        for degrees in (0, 17, 33, 45, 71, 108):
            yaw = math.radians(degrees)
            c, s = math.cos(yaw), math.sin(yaw)
            live = np.zeros((320, 320), dtype=np.uint8)
            live[150:190, 150:190] = 1
            spots = [(160, 160), (163, 171), (177, 158), (181, 181)]
            for spot in spots:
                live[spot] = 2
            layers = self.router.layers([], live, {'yaw_rad': yaw, 'translation_xy_m': [4.5, 3.]})
            hits = np.argwhere(layers['lidar'])
            for spot in spots:
                x, y = -16 + (spot[0] + .5) * .1, -16 + (spot[1] + .5) * .1
                centre = np.array([c * x - s * y + 4.5, s * x + c * y + 3.])
                distance = np.hypot(*((-16 + (hits + .5) * .1) - centre).T)
                self.assertLess(distance.min(), .075, degrees)       # the cell holding it is marked
            self.assertLessEqual(len(hits), 9 * len(spots), degrees)
            self.assertFalse((layers['lidar'] & layers['seen']).any())


class ObjectStandoffTests(unittest.TestCase):
    def test_a_configured_standoff_stops_the_route_that_far_from_a_small_object_facing_it(self):
        import site_route
        router = SiteRouter(site(), allow_unseen_global=True)
        placement = {'state': 'placed', 'transform': {'yaw_rad': 0., 'translation_xy_m': [0., 0.]}, 'source': object(),
                     'map_age_s': 1., 'scans_published': 100, 'link_down': False, 'confidence': {'best': .3, 'runner_up': .2}}
        live = Live(); live.data['pose'] = {'x': 1., 'y': 3., 'yaw_rad': 0.}
        target = {'object_id': 'o1', 'label': 'green apple', 'xy_m': [4., 3.], 'uncertainty_m': .12}
        def goal_distance():
            result = preview_route(router, PlacementEpoch(router.identity), placement, live.read(), [{**DOOR, 'state': 'open'}],
                                   {'site_id': 'site', 'model_revision': 'rev'}, motion_enabled=True, max_route_m=10., target=dict(target))
            self.assertEqual(result['status'], 'route', result)
            return math.dist(result['goal_xy_m'], target['xy_m']), result
        near, _ = goal_distance()
        self.assertLessEqual(near, .5)                       # built-in: right up to it
        with patch.object(site_route, 'OBJECT_STANDOFFS_M', (1.2, 1.3, 1.4, 1.1, 1.)):
            far, result = goal_distance()
        self.assertAlmostEqual(far, 1.2, delta=.06)          # Go2's camera can still see it from here
        self.assertLess(result['goal_xy_m'][0], 4.)          # on Go2's side of it
        self.assertEqual(result['target']['standoff_m'], 1.2)
