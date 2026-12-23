"""Bounded 2-D LiDAR-to-blueprint registration, independent of simulator state.

The input is a gravity-level scan and a separately supplied static blueprint.
Target objects, scene seeds, labels, simulator poses and target coordinates are
not inputs. Covariance is a local linearized fit estimate, not a calibrated
probability of global correctness. Distinct near-equal fits cause abstention.
"""
from __future__ import annotations

import math
import numpy as np


def wrap(angle):
    return (angle+np.pi) % (2*np.pi)-np.pi


def box_segments(boxes):
    segments = []
    for box in boxes:
        x, y = box['position'][:2]
        a, b = box['half_size'][:2]
        yaw = box.get('yaw', 0.)
        c, s = math.cos(yaw), math.sin(yaw)
        corners = np.array([[-a, -b], [a, -b], [a, b], [-a, b]]) @ np.array([[c, s], [-s, c]]) + [x, y]
        segments.extend(np.stack([corners, np.roll(corners, -1, axis=0)], axis=1))
    return np.asarray(segments, dtype=float).reshape(-1, 2, 2)


class BlueprintLocalizer:
    """Global acquisition followed by scan-only local tracking, with no fallback pose."""
    def __init__(self, blueprint):
        self.segments = np.asarray(blueprint.get('segments', box_segments(blueprint.get('objects', []))), dtype=float)
        if self.segments.ndim != 3 or self.segments.shape[1:] != (2, 2) or not np.isfinite(self.segments).all():
            raise ValueError('blueprint requires finite 2-D segments')
        self.bounds = blueprint.get('bounds', {'x': [-3.5, 3.5], 'y': [-2.5, 2.5]})
        self.a = self.segments[:, 0]
        self.edge = self.segments[:, 1]-self.a
        self.length2 = np.sum(self.edge*self.edge, axis=1)
        if len(self.a) < 3 or (self.length2 < 1e-8).any():
            raise ValueError('blueprint requires at least three nonzero segments')
        self.normal = np.stack([-self.edge[:, 1], self.edge[:, 0]], axis=1)/np.sqrt(self.length2[:, None])
        self.pose = None
        self.epoch = None
        self.last_stamp = None
        self.blueprint_id = blueprint.get('id')

    def _nearest(self, points):
        diff = points[..., None, :]-self.a
        t = np.clip(np.sum(diff*self.edge, axis=-1)/self.length2, 0., 1.)
        closest = self.a+t[..., None]*self.edge
        distance2 = np.sum((points[..., None, :]-closest)**2, axis=-1)
        ids = np.argmin(distance2, axis=-1)
        chosen = np.take_along_axis(closest, ids[..., None, None], axis=-2)[..., 0, :]
        return chosen, np.sqrt(np.min(distance2, axis=-1)), ids

    @staticmethod
    def _world(points, poses):
        poses = np.asarray(poses)
        c, s = np.cos(poses[..., 2]), np.sin(poses[..., 2])
        x = c[..., None]*points[:, 0]-s[..., None]*points[:, 1]+poses[..., 0, None]
        y = s[..., None]*points[:, 0]+c[..., None]*points[:, 1]+poses[..., 1, None]
        return np.stack([x, y], axis=-1)

    def _fit(self, points, pose):
        pose = np.asarray(pose).copy()
        for _ in range(24):
            transformed = self._world(points, pose)
            closest, distance, _ = self._nearest(transformed)
            keep = distance < .45
            if np.count_nonzero(keep) < 12:
                break
            weight = np.minimum(1., .07/np.maximum(distance[keep], 1e-8))
            source, target = transformed[keep], closest[keep]
            source_mean = np.average(source, axis=0, weights=weight)
            target_mean = np.average(target, axis=0, weights=weight)
            covariance = ((source-source_mean)*weight[:, None]).T @ (target-target_mean)
            u, _, vt = np.linalg.svd(covariance)
            correction = vt.T @ np.diag([1., np.linalg.det(vt.T@u.T)]) @ u.T
            angle = math.atan2(correction[1, 0], correction[0, 0])
            translation = target_mean-correction@source_mean
            pose[:2] = correction@pose[:2]+translation
            pose[2] = wrap(pose[2]+angle)
            if np.linalg.norm(translation) < 1e-5 and abs(angle) < 1e-5:
                break
        _, distance, ids = self._nearest(self._world(points, pose))
        loss = float(np.mean(np.minimum(distance, .25)**2))
        return loss, pose, distance, ids

    def _global(self, points):
        x = np.arange(self.bounds['x'][0], self.bounds['x'][1]+.01, .5)
        y = np.arange(self.bounds['y'][0], self.bounds['y'][1]+.01, .5)
        yaw = np.arange(-np.pi, np.pi, np.pi/9)
        poses = np.stack(np.meshgrid(x, y, yaw, indexing='ij'), axis=-1).reshape(-1, 3)
        # Coarse evaluation uses evenly spaced measured hits, not a generated map scan.
        subset = points[np.linspace(0, len(points)-1, min(72, len(points)), dtype=int)]
        scores = []
        for start in range(0, len(poses), 64):
            _, distance, _ = self._nearest(self._world(subset, poses[start:start+64]))
            scores.extend(np.mean(np.minimum(distance, .4)**2, axis=-1))
        seeds = []
        for i in np.argsort(scores):
            candidate = poses[i]
            if all(np.linalg.norm(candidate[:2]-p[:2]) > .45 or abs(wrap(candidate[2]-p[2])) > .3 for p in seeds):
                seeds.append(candidate)
            if len(seeds) == 24:
                break
        return [self._fit(points, seed) for seed in seeds]

    def estimate(self, scan, prior=None):
        epoch, stamp = scan.get('epoch'), scan.get('simulation_ns')
        result = {'pose': None, 'trusted': False, 'confidence': 0., 'covariance': None,
                  'inliers': 0, 'residual_m': None, 'reason': None,
                  'epoch': epoch, 'simulation_ns': stamp, 'blueprint_id': self.blueprint_id,
                  'method': 'measured planar LiDAR matched to static blueprint',
                  'confidence_kind': 'fit quality; not calibrated probability'}
        if epoch != self.epoch:
            self.pose, self.last_stamp, self.epoch = None, None, epoch
        if not isinstance(stamp, int) or (self.last_stamp is not None and stamp <= self.last_stamp):
            result['reason'] = 'missing or non-increasing scan timestamp'
            return result
        self.last_stamp = stamp
        ranges = np.array([np.nan if v is None else v for v in scan.get('ranges_m', [])], dtype=float)
        angles = np.asarray(scan.get('angles_rad', []), dtype=float)
        if ranges.shape != angles.shape or ranges.ndim != 1 or not np.isfinite(angles).all():
            result['reason'] = 'invalid scan dimensions'
            return result
        valid = np.isfinite(ranges) & (ranges > .15) & (ranges < scan.get('max_range_m', 12.))
        if np.count_nonzero(valid) < 35:
            result['reason'] = 'insufficient measured returns'
            return result
        points = np.stack([ranges[valid]*np.cos(angles[valid]), ranges[valid]*np.sin(angles[valid])], axis=-1)
        offset = np.asarray(scan.get('sensor_offset_body_m', [0., 0., 0.]), dtype=float)
        points += offset[:2]
        guess = self.pose if prior is None else np.asarray(prior, dtype=float)
        global_search = guess is None
        if guess is not None:
            if np.shape(guess) != (3,) or not np.isfinite(guess).all():
                result['reason'] = 'invalid estimated prior'
                return result
            candidates = [self._fit(points, guess+np.array([dx, dy, da])) for dx, dy, da in
                          [(0, 0, 0), (.12, 0, 0), (-.12, 0, 0), (0, .12, 0), (0, -.12, 0)]]
            tracked = min(candidates, key=lambda c: c[0])
            # Unmapped clutter contributes clipped loss even for a good fit.
            # Reacquire on insufficient structural support, not total loss.
            if np.mean(tracked[2] < .10) < .60:
                global_search = True
        if global_search:
            candidates = self._global(points)
        candidates.sort(key=lambda c: c[0])
        loss, pose, distance, ids = candidates[0]
        inlier = distance < .10
        count = int(np.count_nonzero(inlier))
        coverage = float(np.mean(inlier))
        residual = float(np.sqrt(np.mean(distance[inlier]**2))) if count else None
        result.update(inliers=count, residual_m=residual, inlier_fraction=coverage,
                      global_search=global_search, loss=loss)
        if not all(self.bounds[k][0] <= pose[i] <= self.bounds[k][1] for i, k in enumerate(('x', 'y'))):
            result['reason'] = 'fit outside blueprint search bounds'
            return result
        if count < 35 or coverage < .60 or residual is None or residual > .065:
            result['reason'] = 'insufficient agreement with static structure'
            return result
        normals = self.normal[ids[inlier]]
        direction_eigen = np.linalg.eigvalsh(normals.T@normals/count)
        if direction_eigen[0] < .08:
            result['reason'] = 'structure constrains only one spatial direction'
            return result
        if global_search:
            alternate = [c for c in candidates[1:] if np.linalg.norm(c[1][:2]-pose[:2]) > .35 or abs(wrap(c[1][2]-pose[2])) > .15]
            margin = float(alternate[0][0]-loss) if alternate else None
            result['alternate_loss_margin'] = margin
            if alternate and margin < max(.0006, .20*loss):
                result['reason'] = 'multiple distinct blueprint matches'
                return result
        rotated = self._world(points[inlier], [0., 0., pose[2]])
        jacobian = np.c_[normals, np.sum(normals*np.c_[-rotated[:, 1], rotated[:, 0]], axis=1)]
        hessian = jacobian.T@jacobian
        if np.linalg.cond(hessian) > 1e5:
            result['reason'] = 'ill-conditioned pose fit'
            return result
        variance = max(residual**2, float(scan.get('noise', {}).get('range_sigma_m', .015))**2)
        covariance = np.linalg.inv(hessian)*variance
        # A local least-squares fit cannot average away a common range bias.
        bias = float(scan.get('noise', {}).get('bias_bound_m', .02))
        covariance += np.diag([bias*bias, bias*bias, (.005)**2])
        self.pose = pose.copy()
        result.update(pose=pose.tolist(), trusted=True, covariance=covariance.tolist(),
                      confidence=float(coverage*math.exp(-residual/.1)), reason='supported by static structure')
        return result
