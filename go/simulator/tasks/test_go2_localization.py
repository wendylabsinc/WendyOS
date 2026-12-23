import json
import math
import sys
from pathlib import Path
import tempfile
import unittest

import numpy as np
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from go2_localization import Go2Localization, rotation


def wall(a, b, name='Wall'):
    (ax, ay), (bx, by) = a, b
    return {'category': name, 'vertices': [[ax, ay, 0], [bx, by, 0], [bx, by, 2.4], [ax, ay, 2.4]], 'triangles': [[0, 1, 2], [0, 2, 3]]}


def floor(corners):
    xs, ys = [c[0] for c in corners], [c[1] for c in corners]
    cells = [(x, y) for x in range(min(xs), max(xs)) for y in range(min(ys), max(ys)) if inside(corners, x+.5, y+.5)]
    return [{'category': 'Floor', 'vertices': [[x, y, 0], [x+1, y, 0], [x+1, y+1, 0], [x, y+1, 0]], 'triangles': [[0, 1, 2], [0, 2, 3]]} for x, y in cells]


def inside(corners, x, y):
    hit = False
    for i in range(len(corners)):
        (ax, ay), (bx, by) = corners[i], corners[(i+1) % len(corners)]
        if (ay > y) != (by > y) and x < ax + (y-ay)*(bx-ax)/(by-ay):
            hit = not hit
    return hit


def room(corners, with_floor=True):
    return {'schema': 'wendy.site-preview.v1', 'site_id': 'site', 'model_revision': 'rev', 'model_sha256': 'a'*64,
            'meshes': [wall(corners[i], corners[(i+1) % len(corners)]) for i in range(len(corners))]
            + [{'category': 'Table', 'vertices': [[1, 1, 0], [2, 1, 0], [2, 2, 0]], 'triangles': [[0, 1, 2]]}]
            + (floor(corners) if with_floor else [])}


L_SHAPE = [(0, 0), (7, 0), (7, 3), (4, 3), (4, 6), (0, 6)]
SQUARE = [(0, 0), (5, 0), (5, 5), (0, 5)]


def scan(corners, yaw, offset, scans=100, pose=(0., 0., 0., 0.)):
    """What Go2 would report if its SLAM frame sat at `offset`, turned by `yaw`, in the site."""
    points = []
    for i in range(len(corners)):
        a, b = np.array(corners[i], float), np.array(corners[(i+1) % len(corners)], float)
        for t in np.linspace(0, 1, int(np.linalg.norm(b-a)/.025)+1):
            points.append(a + t*(b-a))
    slam = (np.array(points) - offset) @ rotation(yaw)
    return {'schema': 'wendy.go2-map-points.v1', 'tall': np.round(slam, 2).tolist(), 'low': [[.5, .5]],
            'pose': list(pose), 'trajectory': [[0, 0], [.2, 0]], 'scans_published': scans}


class Go2LocalizationTests(unittest.TestCase):
    def test_places_go2_in_distinctive_room_and_stays_display_only(self):
        truth_yaw, truth_offset = math.radians(130), np.array([2.5, 1.5])
        engine = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, truth_yaw, truth_offset, pose=(1., 0., 0., .3)))
        self.assertTrue(engine.read()); engine.align()
        status = engine.status()
        self.assertEqual(status['state'], 'placed')
        self.assertTrue(status['display_only']); self.assertFalse(status['navigation_ready'])
        for forbidden in ('map_epoch', 'grid', 'registration_id'):
            self.assertNotIn(forbidden, status)
        expected = truth_offset + rotation(truth_yaw) @ [1., 0.]
        self.assertLess(math.hypot(status['pose']['x']-expected[0], status['pose']['y']-expected[1]), .08)
        self.assertLess(abs(math.atan2(math.sin(status['pose']['yaw_rad']-truth_yaw-.3), math.cos(status['pose']['yaw_rad']-truth_yaw-.3))), math.radians(2))
        self.assertGreater(status['wall_agreement'], .9)
        self.assertTrue(all(row[2] == 1 for row in status['tall']))

    def test_refuses_to_guess_in_symmetric_room(self):
        engine = Go2Localization(room(SQUARE), lambda: scan(SQUARE, .4, np.array([2., 3.])))
        engine.read(); engine.align()
        status = engine.status()
        self.assertEqual(status['state'], 'unsure'); self.assertIsNone(status['pose']); self.assertEqual(status['tall'], [])
        self.assertLess(status['confidence']['best']-status['confidence']['runner_up'], .03)
        self.assertIsNotNone(engine.last_candidates)
        self.assertGreaterEqual(len(engine.last_candidates), 2)
        self.assertGreaterEqual(engine.last_candidates[0][0], engine.last_candidates[1][0])

    def test_too_small_a_map_is_not_placed(self):
        data = scan(L_SHAPE, 0, np.array([1., 1.])); data['tall'] = data['tall'][:100]
        engine = Go2Localization(room(L_SHAPE), lambda: data)
        engine.read(); engine.align()
        self.assertEqual(engine.status()['state'], 'starting'); self.assertIsNone(engine.status()['pose'])

    def test_mapper_restart_voids_placement_and_dropout_keeps_last_map(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder)/'go2-localization.json'
            feed = {'data': scan(L_SHAPE, 1., np.array([2., 2.]), scans=500)}
            def fetch():
                if feed['data'] is None: raise OSError('link down')
                return feed['data']
            engine = Go2Localization(room(L_SHAPE), fetch, path)
            engine.read(); engine.align()
            first = engine.status()['pose']; self.assertIsNotNone(first)
            self.assertTrue(json.loads(path.read_text())['display_only'])
            feed['data'] = None
            self.assertFalse(engine.read())
            status = engine.status()
            self.assertTrue(status['link']['down']); self.assertEqual(status['pose'], first)
            # A restart resets the SLAM origin: the saved placement must not survive it.
            feed['data'] = scan(L_SHAPE, 2., np.array([5., 1.]), scans=12)
            self.assertTrue(engine.read())
            self.assertIsNone(engine.status()['pose']); self.assertEqual(engine.status()['link']['drops'], 1)
            engine.align()
            moved = engine.status()['pose']
            self.assertLess(math.hypot(moved['x']-5, moved['y']-1), .08)
            # A reloaded service with a stale saved placement also detects the restart.
            reloaded = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, 0., np.array([1., 1.]), scans=3), path)
            reloaded.read()
            self.assertIsNone(reloaded.status()['pose'])

    def test_path_through_a_wall_or_off_the_floor_rules_a_placement_out(self):
        engine = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, 0., np.array([2., 2.])))
        engine.read()
        source = engine.source
        good = {'yaw_rad': 0., 'translation_xy_m': [2., 2.]}
        self.assertGreater(engine.field.quality(source, good), .9)
        crossing = {**source, 'trajectory': np.array([[x/10, 0.] for x in range(0, 80)])}   # walks out through the x=7 wall
        self.assertEqual(engine.field.quality(crossing, good), 0.)
        outside = {**source, 'trajectory': np.array([[4., 3.]]), 'pose': [4., 3., 0., 0.]}  # site (6, 5): the missing corner of the L
        self.assertEqual(engine.field.quality(outside, good), 0.)

    def test_fast_pose_moves_go2_between_map_reads_and_detects_restart(self):
        now = [100.]
        fast = {'status': {'slam_pose': {'x': 1., 'y': 0., 'yaw_deg': 90.}, 'scans_published': 101}}
        engine = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, 0., np.array([2., 2.])), clock=lambda: now[0], fetch_pose=lambda: fast)
        self.assertEqual(engine.pose_status()['state'], 'waiting')
        engine.read(); engine.align()
        start = engine.pose_status()['pose']
        self.assertLess(math.hypot(start['x']-2, start['y']-2), .08)
        now[0] = 100.3
        self.assertTrue(engine.read_pose())
        moved = engine.pose_status()
        self.assertFalse(moved['navigation_ready']); self.assertTrue(moved['display_only'])
        self.assertLess(math.hypot(moved['pose']['x']-3, moved['pose']['y']-2), .08)
        self.assertAlmostEqual(moved['pose']['yaw_rad'], math.pi/2, delta=.05)
        self.assertLess(math.hypot(engine.status()['pose']['x']-3, engine.status()['pose']['y']-2), .08)
        fast['status']['scans_published'] = 4          # mapper restarted
        engine.read_pose()
        self.assertIsNone(engine.pose_status()['pose']); self.assertIsNone(engine.status()['pose'])
        fast['status'] = {}
        self.assertFalse(engine.read_pose())

    def test_doors_report_state_and_only_confirmed_doorways_let_lidar_through(self):
        # Two rooms side by side, joined by a plan door in the dividing wall at x=4, y 1..2.
        plan = room([(0, 0), (8, 0), (8, 4), (0, 4)])
        plan['meshes'] += [wall((4, 0), (4, 1)), wall((4, 2), (4, 4)), wall((4, 1), (4, 2), 'Door(Isopen: False)')]
        beyond = [[x/10, y/10] for x in range(50, 75, 2) for y in range(8, 22, 2)]          # LiDAR in the far room, seen through the door
        def source(door_hits):
            data = scan([(0, 0), (4, 0), (4, 1), (4, 0), (4, 4), (4, 2), (4, 4), (0, 4)], 0., np.array([0., 0.]))   # the near room only
            data['tall'] = [p for p in data['tall'] if not (abs(p[0]-4) < .01 and 1 < p[1] < 2)]
            data['tall'] += [[4., y/100] for y in (range(100, 200, 4) if door_hits else [])]
            data['low'] = [[1., 1.]] if door_hits else beyond; data['pose'] = [2., 1.5, 0., 0.]; data['trajectory'] = [[1.5, 1.5], [2., 1.5]]
            return data
        identity = {'yaw_rad': 0., 'translation_xy_m': [0., 0.]}
        engine = Go2Localization(plan, lambda: source(False)); engine.read()
        door = engine.field.door_states(engine.source, identity)[0]
        self.assertEqual(door['state'], 'open'); self.assertGreater(door['rays_through'], 8)
        self.assertGreater(engine.field.sight(engine.source, identity)[0], .95)
        closed = Go2Localization(plan, lambda: source(True)); closed.read()
        self.assertEqual(closed.field.door_states(closed.source, identity)[0]['state'], 'closed')
        # Same LiDAR against a plan with no door there: it is seen through a wall, and suggested as an opening.
        solid = room([(0, 0), (8, 0), (8, 4), (0, 4)]); solid['meshes'] += [wall((4, 0), (4, 4))]
        blind = Go2Localization(solid, lambda: source(False)); blind.read()
        self.assertLess(blind.field.sight(blind.source, identity)[0], .93)
        suggestion = blind.field.suggested_openings(blind.source, identity)[0]
        self.assertLess(abs(suggestion['a'][0]-4), .25); self.assertTrue(.5 <= suggestion['width_m'] <= 1.8)
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder)/'doorways.json'
            path.write_text(json.dumps({'schema': 'wendy.site-doorways.v1', 'site_id': 'site', 'model_revision': 'rev', 'model_sha256': 'a'*64,
                                        'doorways': [{'name': 'Side door', 'a': suggestion['a'], 'b': suggestion['b']}]}))
            aware = Go2Localization(solid, lambda: source(False), doors_path=path); aware.read()
            self.assertGreater(aware.field.sight(aware.source, identity)[0], .97)
            self.assertTrue(aware.field.door_states(aware.source, identity)[0]['confirmed_by_operator'])
            ruled_out = json.loads(path.read_text()); ruled_out['dismissed'] = ruled_out.pop('doorways'); ruled_out['doorways'] = []
            path.write_text(json.dumps(ruled_out))
            pillar = Go2Localization(solid, lambda: source(False), doors_path=path); pillar.read()
            self.assertEqual(pillar.field.suggested_openings(pillar.source, identity), [])
            self.assertLess(pillar.field.sight(pillar.source, identity)[0], .93)      # dismissing does not open the wall
            ruled_out['doorways'] = ruled_out.pop('dismissed'); path.write_text(json.dumps(ruled_out))
            path.write_text(path.read_text().replace('"rev"', '"another-revision"'))
            other = Go2Localization(solid, lambda: source(False), doors_path=path)
            self.assertEqual(other.field.doors, [])

    def test_same_answer_found_from_two_seeds_is_not_a_rival(self):
        engine = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, math.radians(40), np.array([3., 2.])))
        engine.read()
        found, best, rival = engine.field.locate(engine.source)
        self.assertGreater(best, .9)
        self.assertLess(rival, best-.2)      # the only real alternatives are clearly worse
        self.assertLess(math.hypot(found['translation_xy_m'][0]-3, found['translation_xy_m'][1]-2), .08)

    def test_frozen_mapper_hides_the_pose_until_it_tracks_again(self):
        fast = {'status': {'slam_pose': {'x': 0., 'y': 0., 'yaw_deg': 0.}, 'scans_published': 101, 'slam_health': {'consecutive_rejects': 0, 'confidence': 1.}}}
        engine = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, 0., np.array([2., 2.])), fetch_pose=lambda: fast)
        engine.read(); engine.read_pose(); engine.align()
        self.assertEqual(engine.status()['state'], 'placed')
        fast['status']['slam_health'] = {'consecutive_rejects': 40, 'confidence': .1, 'mismatch_reason': 'icp_jump:0.47m'}
        engine.read_pose(); engine.align()
        frozen = engine.status()
        self.assertEqual(frozen['state'], 'mapper_stuck'); self.assertIsNone(frozen['pose']); self.assertEqual(frozen['tall'], [])
        self.assertEqual(frozen['mapper'], {'rejects': 40, 'reason': 'icp_jump:0.47m'})
        self.assertEqual(engine.pose_status()['state'], 'mapper_stuck'); self.assertIsNone(engine.pose_status()['pose'])
        fast['status']['slam_health'] = {'consecutive_rejects': 0, 'confidence': 1.}
        engine.read_pose()
        self.assertEqual(engine.status()['state'], 'placed'); self.assertIsNotNone(engine.pose_status()['pose'])

    def test_sparse_standing_still_map_is_placed_or_left_unsure_never_misplaced(self):
        rng = np.random.default_rng(3)
        full = scan(L_SHAPE, math.radians(200), np.array([5., 1.5]))
        for count in (400, 300, 260):
            data = {**full, 'tall': [full['tall'][i] for i in rng.choice(len(full['tall']), count, replace=False)]}
            engine = Go2Localization(room(L_SHAPE), lambda: data)
            engine.read(); engine.align()
            pose = engine.status()['pose']
            if pose is not None:
                self.assertLess(math.hypot(pose['x']-5, pose['y']-1.5), .1)
            else:
                self.assertEqual(engine.status()['state'], 'unsure')

    def test_new_mapper_map_id_voids_a_saved_placement_even_if_the_scan_counter_is_higher(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder)/'go2-localization.json'
            fast = {'status': {'slam_pose': {'x': 0., 'y': 0., 'yaw_deg': 0.}, 'scans_published': 90, 'map_epoch': 'epoch-a'}}
            first = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, 0., np.array([2., 2.]), scans=90), path, fetch_pose=lambda: fast)
            first.read(); first.read_pose(); first.align()
            self.assertEqual(first.status()['state'], 'placed')
            self.assertEqual(json.loads(path.read_text())['map_epoch'], 'epoch-a')
            # Service restarts, and so did the mapper: more scans than before, different map.
            later = {'status': {'slam_pose': {'x': 0., 'y': 0., 'yaw_deg': 0.}, 'scans_published': 400, 'map_epoch': 'epoch-b'}}
            moved = scan(L_SHAPE, 1.2, np.array([5., 1.]), scans=400)
            second = Go2Localization(room(L_SHAPE), lambda: moved, path, fetch_pose=lambda: later)
            self.assertEqual(second.state, 'placed')            # loaded from disk
            second.read_pose()
            self.assertIsNone(second.transform)                  # and thrown away on the new map ID
            second.read(); second.align()
            pose = second.status()['pose']
            self.assertLess(math.hypot(pose['x']-5, pose['y']-1), .1)
            # Same map ID across a service restart keeps the placement.
            third = Go2Localization(room(L_SHAPE), lambda: moved, path, fetch_pose=lambda: later)
            third.read_pose()
            self.assertIsNotNone(third.transform)

    def test_placement_is_sticky_while_go2_moves_and_only_nudged_at_rest(self):
        now = [1000.]
        truth = {'yaw': 0., 'offset': np.array([2., 2.])}
        pose = [0., 0., 0., 0.]
        engine = Go2Localization(room(L_SHAPE), lambda: scan(L_SHAPE, truth['yaw'], truth['offset'], pose=tuple(pose)), clock=lambda: now[0])
        engine.read(); engine.align()
        placed = dict(engine.transform)
        self.assertEqual(engine.status()['state'], 'placed')
        # The mapper's map drifts by 5 degrees while Go2 turns: the old code re-fitted at once.
        truth['yaw'] = math.radians(5); pose[3] = math.radians(60)
        now[0] += 2; engine.read(); engine.align()
        self.assertEqual(engine.transform, placed)                      # moving: untouched
        now[0] += 3; engine.read(); engine.align()
        self.assertEqual(engine.transform, placed)                      # just stopped: still untouched
        engine.hold(60)
        now[0] += 20; engine.read(); engine.align()
        self.assertEqual(engine.transform, placed)                      # a caller is holding it
        now[0] += 60; engine.read(); engine.align()
        nudged = engine.transform
        self.assertNotEqual(nudged, placed)                             # at rest and released: corrected
        self.assertLessEqual(abs(nudged['yaw_rad']-placed['yaw_rad']), math.radians(1.01))   # by a nudge, not a jump
        self.assertLessEqual(math.dist(nudged['translation_xy_m'], placed['translation_xy_m']), .18)
        self.assertEqual(engine.status()['state'], 'placed')

    def test_rejects_malformed_source(self):
        engine = Go2Localization(room(L_SHAPE), lambda: {'schema': 'other'})
        self.assertFalse(engine.read()); self.assertEqual(engine.status()['state'], 'waiting')


if __name__ == '__main__':
    unittest.main()
