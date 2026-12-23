"""Bounded reference viewpoints on real wall faces, plus open-floor coverage."""
import math
import numpy as np
from .gaussians import camera_pose

RECIPE = dict(version=2, wall_spacing_m=.5, wall_offsets_m=[.12, .30],
              mounting_heights_m=[1.2, 1.6, 2., 2.4], yaw_offsets_deg=[-60, -30, 0, 30, 60],
              pitches_deg=[-40, -20, 0, 10], max_wall_views=2048, seed=20261207)


def inside_triangles(point, triangles):
    edges = np.roll(triangles, -1, axis=1)-triangles
    delta = np.asarray(point)-triangles
    cross = edges[:, :, 0]*delta[:, :, 1]-edges[:, :, 1]*delta[:, :, 0]
    return bool((((cross.min(axis=1) >= -1e-7) | (cross.max(axis=1) <= 1e-7)) &
                 (np.ptp(cross, axis=1) > 1e-8)).any())


def wall_faces(scene):
    """Retain solid vertical triangles, including gaps around doors/windows."""
    for wall in scene.preview['meshes']:
        if wall['category'] != 'Wall':
            continue
        vertices = np.asarray(wall['vertices'], dtype=float)
        triangles = vertices[np.asarray(wall['triangles'], dtype=int)]
        normals = np.cross(triangles[:, 1]-triangles[:, 0], triangles[:, 2]-triangles[:, 0])
        area = np.linalg.norm(normals, axis=1)
        valid = (area > .02) & (np.abs(normals[:, 2]) < .02*area)
        if not valid.any():
            continue
        triangles, normals, area = triangles[valid], normals[valid], area[valid]
        normal = normals[np.argmax(area), :2].copy()
        normal /= np.linalg.norm(normal)
        tangent = np.array([-normal[1], normal[0]])
        aligned = np.abs(normals[:, :2]@normal)/area > .995
        triangles = triangles[aligned]
        offsets = triangles[:, 0, :2]@normal
        for plane in np.unique(np.round(offsets, 3)):
            face = triangles[np.abs(offsets-plane) < .001]
            projected = np.stack((face[:, :, :2]@tangent, face[:, :, 2]), axis=-1)
            yield wall.get('id', wall.get('name', 'wall')), normal, tangent, float(plane), projected


def wall_samples(scene, recipe=RECIPE):
    samples, seen = [], set()
    for wall_id, normal, tangent, plane, triangles in wall_faces(scene):
        low, high = triangles.reshape(-1, 2).min(axis=0), triangles.reshape(-1, 2).max(axis=0)
        if high[0]-low[0] < .24:
            continue
        stations = np.linspace(low[0]+.12, high[0]-.12,
                               max(2, math.ceil((high[0]-low[0]-.24)/recipe['wall_spacing_m'])+1))
        heights = sorted(set(round(min(h, high[1]-scene.floor-.15), 4) for h in recipe['mounting_heights_m']))
        for along in stations:
            surface = normal*plane+tangent*along
            for height in heights:
                if height < .6 or not inside_triangles([along, height+scene.floor], triangles):
                    continue
                for sign in (-1, 1):
                    inward = normal*sign
                    # The first centimetres must leave the solid wall into the room.
                    if not scene.camera_clear(surface+inward*.06, height, clearance=.015):
                        continue
                    if not scene.contains_floor(surface+inward*.45):
                        continue
                    for offset in recipe['wall_offsets_m']:
                        xy = surface+inward*offset
                        if not scene.camera_clear(xy, height):
                            continue
                        for yaw_offset in recipe['yaw_offsets_deg']:
                            yaw = math.atan2(inward[1], inward[0])+math.radians(yaw_offset)
                            for pitch_deg in recipe['pitches_deg']:
                                pitch = math.radians(pitch_deg)
                                ahead = xy+.35*np.array([math.cos(yaw), math.sin(yaw)])
                                if not scene.camera_clear(ahead, height+.35*math.tan(pitch)):
                                    continue
                                key = (*np.rint(xy/.025).astype(int), round(height, 2), round(yaw, 3), pitch_deg)
                                if key in seen:
                                    continue
                                seen.add(key)
                                samples.append(dict(kind='wall', wall_id=wall_id, xy=xy.tolist(), height_m=height,
                                                    yaw=yaw, pitch=pitch, wall_offset_m=offset,
                                                    inward=inward.tolist(), tangent=tangent.tolist()))
    total = len(samples)
    if total > recipe['max_wall_views']:
        # Round-robin shuffled strata preserve heights, angles and every wall.
        groups = {}
        for sample in samples:
            key = (sample['wall_id'], sample['height_m'], round(sample['yaw'], 3), sample['pitch'])
            groups.setdefault(key, []).append(sample)
        rng = np.random.default_rng(recipe['seed'])
        groups = list(groups.values())
        for group in groups:
            rng.shuffle(group)
        rng.shuffle(groups)
        samples = []
        while groups and len(samples) < recipe['max_wall_views']:
            for group in groups:
                if group and len(samples) < recipe['max_wall_views']:
                    samples.append(group.pop())
            groups = [group for group in groups if group]
    return samples, total


def reference_samples(scene):
    samples, wall_candidates = wall_samples(scene)
    # Keep the original open-floor distribution as a separate validation stratum.
    points = np.array([np.array(t)+.25 for t in scene.tiles() if scene.valid_pose(np.array(t)+.25)])
    if len(points):
        chosen = [int(np.argmin(np.linalg.norm(points-points.mean(axis=0), axis=1)))]
        for _ in range(min(5, len(points)-1)):
            chosen.append(int(np.argmax(np.min(np.linalg.norm(points[:, None]-points[chosen], axis=2), axis=1))))
        for i in chosen:
            for height, pitch in ((1.05, 0.), (1.65, -.12)):
                for yaw in np.arange(0, 2*math.pi, math.pi/4):
                    samples.append(dict(kind='interior', xy=points[i].tolist(), height_m=height, yaw=float(yaw), pitch=pitch))
    return samples, dict(RECIPE, wall_candidates=wall_candidates, wall_samples=sum(s['kind']=='wall' for s in samples),
                         interior_samples=sum(s['kind']=='interior' for s in samples))


def sample_pose(sample, scene):
    return camera_pose(*sample['xy'], sample['height_m'], sample['yaw'], sample['pitch'], scene.floor)


def validation_pose(sample, scene):
    """Perturb along the wall into held-out positions, never into its solid face."""
    for sign in (1, -1):
        candidate = dict(sample)
        if sample['kind'] == 'wall':
            xy = np.array(sample['xy'])+sign*.17*np.array(sample['tangent'])+.025*np.array(sample['inward'])
            candidate.update(xy=xy.tolist(), height_m=sample['height_m']+.07,
                             yaw=sample['yaw']+math.radians(7), pitch=sample['pitch']-math.radians(3))
        else:
            xy = np.array(sample['xy'])+sign*.15*np.array([math.sin(sample['yaw']), -math.cos(sample['yaw'])])
            candidate['xy'] = xy.tolist()
        if scene.camera_clear(xy, candidate['height_m']):
            return sample_pose(candidate, scene)
    return None
