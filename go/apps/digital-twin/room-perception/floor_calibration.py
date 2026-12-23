"""Calibrate a fixed camera against surveyed points on one floor plane."""
import argparse
import hashlib
import json
import math
from pathlib import Path
import uuid

import numpy as np


def points(samples):
    pixels = np.asarray([row['pixel'] for row in samples], dtype=float)
    world = np.asarray([row['map_xy_m'] for row in samples], dtype=float)
    if pixels.shape != (len(samples), 2) or world.shape != pixels.shape:
        raise ValueError('Expected pixel and map coordinate pairs')
    if not np.isfinite(pixels).all() or not np.isfinite(world).all():
        raise ValueError('Floor correspondences must be finite')
    return pixels, world


def normalize(values):
    center = values.mean(axis=0)
    radius = np.linalg.norm(values - center, axis=1).mean()
    if radius < 1e-8:
        raise ValueError('Floor reference points are degenerate')
    scale = np.sqrt(2) / radius
    transform = np.array([[scale, 0, -scale * center[0]], [0, scale, -scale * center[1]], [0, 0, 1]])
    return (values - center) * scale, transform


def cross(origin, a, b):
    return (a[0]-origin[0])*(b[1]-origin[1]) - (a[1]-origin[1])*(b[0]-origin[0])


def hull(values):
    ordered = sorted(set(map(tuple, values)))
    def half(sequence):
        result = []
        for point in sequence:
            while len(result) >= 2 and cross(result[-2], result[-1], point) <= 0:
                result.pop()
            result.append(point)
        return result[:-1]
    return half(ordered) + half(reversed(ordered))


def project(matrix, values):
    homogeneous = np.c_[values, np.ones(len(values))] @ matrix.T
    if np.any(np.abs(homogeneous[:, 2]) < 1e-9):
        raise ValueError('Projection approaches the camera horizon')
    return homogeneous[:, :2] / homogeneous[:, 2:]


class FloorCalibration:
    def __init__(self, data, max_error_m=.15):
        if data.get('version') != 1:
            raise ValueError('Expected version 1 floor calibration')
        for key in ('camera_id', 'map_epoch'):
            if str(uuid.UUID(data[key])) != data[key]:
                raise ValueError('Expected canonical camera and map identity')
        self.source_uncertainty_m=data.get('source_uncertainty_m',0.)
        if isinstance(self.source_uncertainty_m,bool) or not isinstance(self.source_uncertainty_m,(int,float)) or not math.isfinite(self.source_uncertainty_m) or not 0<=self.source_uncertainty_m<=.15:raise ValueError('Invalid map measurement uncertainty')
        self.registration_uncertainty_m = data.get('registration_uncertainty_m', 0.)
        if (type(self.registration_uncertainty_m) not in (int, float)
                or not 0 <= self.registration_uncertainty_m <= .3):
            raise ValueError('Invalid map registration uncertainty')
        self.camera_id, self.map_epoch = data['camera_id'], data['map_epoch']
        self.size = tuple(data['image_size'])
        if len(self.size) != 2 or any(type(v) is not int or v < 1 for v in self.size):
            raise ValueError('Invalid calibration image size')
        fit, checks = data['fit_points'], data['check_points']
        if not 6 <= len(fit) <= 64 or not 2 <= len(checks) <= 32:
            raise ValueError('Provide 6–64 fit points and 2–32 independent check points')
        pixels, world = points(fit)
        check_pixels, check_world = points(checks)
        for pixel_group, world_group in ((pixels, world), (check_pixels, check_world)):
            if np.any(pixel_group < 0) or np.any(pixel_group >= self.size) or np.any(world_group < -16) or np.any(world_group >= 16):
                raise ValueError('Correspondence lies outside the image or map')
        if len(set(map(tuple,pixels)))!=len(pixels) or len(set(map(tuple,world)))!=len(world) or len(set(map(tuple,check_pixels)))!=len(check_pixels) or len(set(map(tuple,check_world)))!=len(check_world):raise ValueError('Choose distinct landmarks for every correspondence')
        if set(map(tuple, pixels)) & set(map(tuple, check_pixels)) or set(map(tuple, world)) & set(map(tuple, check_world)):
            raise ValueError('Check points must be independent of fit points')
        self.coverage = hull(pixels)
        if len(self.coverage) < 3 or not all(self.covers(p) for p in check_pixels):
            raise ValueError('Check points must lie inside the floor calibration area')
        a, ta = normalize(pixels)
        b, tb = normalize(world)
        rows = []
        for (x, y), (u, v) in zip(a, b):
            rows.extend(([x,y,1,0,0,0,-u*x,-u*y,-u], [0,0,0,x,y,1,-v*x,-v*y,-v]))
        _, singular, vectors = np.linalg.svd(rows, full_matrices=False)
        if singular[-2] < .001 * singular[0]:
            raise ValueError('Floor reference points are poorly distributed')
        self.matrix = np.linalg.inv(tb) @ vectors[-1].reshape(3, 3) @ ta
        denominators = np.c_[self.coverage, np.ones(len(self.coverage))] @ self.matrix[2]
        if not (np.all(denominators > 1e-9) or np.all(denominators < -1e-9)):
            raise ValueError('Calibration area crosses the camera horizon')
        self.error_m = max(float(np.linalg.norm(project(self.matrix, p)-w, axis=1).max()) for p, w in ((pixels, world), (check_pixels, check_world)))
        if not np.isfinite(self.error_m) or self.error_m > max_error_m:
            raise ValueError('Floor calibration exceeds the map error limit')
        self.identity = hashlib.sha256(json.dumps(data, sort_keys=True).encode()).hexdigest()

    def covers(self, pixel):
        return all(cross(a, b, pixel) >= -1e-9 for a,b in zip(self.coverage, self.coverage[1:]+self.coverage[:1]))

    def locate(self, box, image_size, epoch):
        if tuple(image_size) != self.size or epoch != self.map_epoch:
            raise ValueError('Floor calibration does not match current image or map epoch')
        left, top, right, bottom = box
        width, height = self.size
        x, y = (left+right)*width/2, bottom*height
        # The contact pixel is approximate. Include box extent and a minimum
        # pixel tolerance in the position error budget.
        dx, dy = max(3, (right-left)*width/2), max(3, (bottom-top)*height/2)
        samples = [(x,y), *((x+i*dx,y+j*dy) for i in (-1,1) for j in (-1,1))]
        if not all(self.covers(p) for p in samples):
            raise ValueError('Object lies outside validated floor coverage')
        projected = project(self.matrix, samples)
        if not np.isfinite(projected).all() or np.any(projected < -16) or np.any(projected >= 16):
            raise ValueError('Object projection lies outside the map')
        uncertainty = (self.source_uncertainty_m + self.registration_uncertainty_m + self.error_m
                       + float(np.linalg.norm(projected[1:]-projected[0], axis=1).max()))
        return projected[0].tolist(), uncertainty


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('correspondences', type=Path)
    args = parser.parse_args()
    calibration = FloorCalibration(json.loads(args.correspondences.read_text()))
    print(json.dumps({'camera_id': calibration.camera_id, 'map_epoch': calibration.map_epoch,
                      'max_error_m': calibration.error_m, 'calibration_id': calibration.identity}))
