"""Experimental simulation-only curves; never connected to robot control.

Candidates are cubic Hermite curves sampled at <= 1 cm in x. A configured
0.70 x 0.44 m body rectangle is checked against occupied and unknown cells.
Cells are inflated by their half diagonal and a 2 cm sampling margin. This is
a sampled feasibility check, not a continuous collision or gait guarantee.
The existing front/flank gate remains an additional independent constraint.
"""
import collections
import math

import numpy as np
from scipy.interpolate import CubicHermiteSpline


BODY_HALF_LENGTH = .35
BODY_HALF_WIDTH = .22


def footprint_clear(cells, pose, margin=.02):
    hits = -16 + (np.argwhere(cells != 1) + .5) * .1
    delta = hits - [pose['x'], pose['y']]
    c, s = math.cos(pose['yaw_rad']), math.sin(pose['yaw_rad'])
    forward = delta[:, 0]*c + delta[:, 1]*s
    left = -delta[:, 0]*s + delta[:, 1]*c
    inflate = math.sqrt(2)*.05 + margin
    return not np.any((abs(forward) <= BODY_HALF_LENGTH+inflate) &
                      (abs(left) <= BODY_HALF_WIDTH+inflate))


def candidates():
    x = np.linspace(0, 3, 301)
    yield np.column_stack((x, x*0, x*0, x*0))
    for side in (-1, 1):
        for door_y in (-.08, 0, .08):
            for angle in (15, 25, 35, 45):
                for offset in (.5, .7, .9):
                    # Start and finish facing forward; bend before the jambs,
                    # then return toward the goal only after clearing the leaf.
                    spline = CubicHermiteSpline(
                        [0, 1, 1.9, 3], [0, door_y, side*offset, 0],
                        [0, side*math.tan(math.radians(angle)), 0, 0])
                    dy = spline(x, 1)
                    curvature = spline(x, 2)/(1+dy*dy)**1.5
                    yield np.column_stack((x, spline(x), np.arctan(dy), curvature))


def plan(fixture, speed=.2):
    from doorway_episode import clearance
    if not math.isfinite(speed) or not 0 < speed <= .3:
        raise ValueError('Curve speed must be positive and at most 0.3 m/s')
    if fixture.config['state'] != 'open':
        return dict(path=None, reason='door_not_known_open', rejected={})
    if fixture.config['gap_m'] < .7:
        return dict(path=None, reason='doorway_too_narrow', rejected={})
    original = fixture.pose
    rejected = collections.Counter()
    best = None
    examined = 0
    accepted = 0
    try:
        for path in candidates():
            examined += 1
            # Bound yaw rate without increasing the 0.4 rad/s turn limit.
            peak = float(np.max(abs(path[:, 3])))
            candidate_speed = min(speed, .4/max(peak, .001))
            if candidate_speed < .05:
                rejected['turn_rate'] += 1
                continue
            for x, y, yaw, curvature in path:
                fixture.pose = dict(x=float(x), y=float(y), yaw_rad=float(yaw))
                cells = fixture.grid()
                widths = fixture.config.get('widths')
                if widths and .5 < x <= 1.65:
                    width = widths[min(len(widths)-1, max(0, int((x-.5)/.25)))]
                    if width < .7:
                        rejected['doorway_too_narrow'] += 1
                        break
                if not footprint_clear(cells, fixture.pose):
                    rejected['swept_body'] += 1
                    break
                if not clearance(fixture, fixture.pose, {'action':'forward_doorway'}):
                    rejected['controller_clearance'] += 1
                    break
            else:
                accepted += 1
                length = float(np.linalg.norm(np.diff(path[:, :2], axis=0), axis=1).sum())
                if best is None or length < best['length_m']:
                    best = dict(path=path.tolist(), length_m=length, speed_mps=candidate_speed)
        return {**(best or dict(path=None, reason='no_guarded_curve')),
                'rejected':dict(rejected), 'candidate_count':examined,
                'accepted_candidates':accepted,
                'physical_readiness':False}
    finally:
        fixture.pose = original


def trial(config):
    from doorway_benchmark import Fixture
    fixture = Fixture(config)
    result = plan(fixture)
    import hashlib
    from pathlib import Path
    result['source_sha256'] = hashlib.sha256(Path(__file__).read_bytes()).hexdigest()
    return dict(fixture.provenance(), scenario=config['name'], mode='curve-feasibility',
                path_found=result['path'] is not None, arrived=False,
                **result)


if __name__ == '__main__':
    import json
    from doorway_benchmark import SCENARIOS, scenario
    for name in SCENARIOS:
        result = trial(scenario(name))
        result.pop('path')
        print(json.dumps(result), flush=True)
